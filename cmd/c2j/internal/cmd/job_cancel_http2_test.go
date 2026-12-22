package cmd

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestJobCancelDoesNotReplayHTTP2(testRun *testing.T) {
	const ready = `{"clientPayloadRevision":"0","status":"READY"}`
	for _, test := range []struct {
		name, status, readback, wantError string
	}{
		{name: "matching successor", status: "200", readback: `{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"disposable-new"}`},
		{name: "missing successor", status: "200", readback: ready, wantError: "outcome unconfirmed"},
		{name: "different successor", status: "200", readback: `{"clientPayloadRevision":"0","status":"CANCELLED","superseded":"another-job"}`, wantError: "outcome unconfirmed"},
		{name: "failed exact read", status: "403", wantError: "exact readback failed"},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			clearJobCancelTaskEnvironment(testRun)
			const token = "disposable-http2-operator"
			testRun.Setenv("JOBDB_BEARER_TOKEN", token)
			const oldPath = "/v1/tenants/test-tenant/jobs/disposable-old"
			steps := []cancelHTTP2Step{
				{route: "GET " + oldPath, status: "200", response: ready},
				{route: "GET /v1/tenants/test-tenant/jobs/disposable-new", status: "200", response: ready},
				{route: "GET /v1/capabilities/job-supersession", status: "200", response: `{"supported":true}`},
				{route: "POST " + oldPath + "/cancel", body: `{"superseded":"disposable-new"}`, refuse: true},
				{route: "GET " + oldPath, status: test.status, response: test.readback},
			}

			out, err := runLinkedCancelHTTP2Fixture(testRun, token, steps, func(serverURL string) (string, error) {
				return executeJobCancel("disposable-old", "--superseded-by", "disposable-new", "--jobdb", serverURL+"/test-tenant", "--json")
			})
			if test.wantError != "" {
				require.ErrorContains(testRun, err, "outcome unconfirmed")
				require.ErrorContains(testRun, err, test.wantError)
				require.Empty(testRun, out)
			} else {
				require.NoError(testRun, err)
				require.JSONEq(testRun, `{"tenant_id":"test-tenant","job_id":"disposable-old","superseded_by":"disposable-new"}`, out)
			}
		})
	}
}

func runLinkedCancelHTTP2Fixture(testRun *testing.T, token string, steps []cancelHTTP2Step, execute func(string) (string, error)) (string, error) {
	testRun.Helper()
	var connections, requests atomic.Int32
	responseWritten := make(chan *tls.Conn, 1)
	teardown := make(chan struct{})
	fixtureDone := make(chan struct{})
	server := httptest.NewUnstartedServer(nil)
	server.EnableHTTP2 = true
	server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
		"h2": func(_ *http.Server, connection *tls.Conn, _ http.Handler) {
			if connections.Add(1) != 1 {
				_ = connection.Close()
				testRun.Error("expected all requests on the original HTTP/2 connection")
				return
			}
			defer close(fixtureDone)
			defer connection.Close()
			if err := connection.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				testRun.Errorf("set fixture deadline: %v", err)
				return
			}
			if err := serveCancelHTTP2(connection, token, steps, &requests, teardown, func() {
				responseWritten <- connection
			}); err != nil {
				testRun.Errorf("HTTP/2 fixture: %v", err)
			}
		},
	}
	server.StartTLS()

	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	trust := x509.NewCertPool()
	trust.AddCert(server.Certificate())
	transport.TLSClientConfig = &tls.Config{RootCAs: trust}
	transport.ForceAttemptHTTP2 = true
	http.DefaultTransport = transport
	testRun.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		http.DefaultTransport = original
		transport.CloseIdleConnections()
	})

	out, err := execute(server.URL)
	select {
	case connection := <-responseWritten:
		close(teardown)
		require.NoError(testRun, connection.NetConn().Close())
		<-fixtureDone
	case <-fixtureDone:
		testRun.Fatalf("HTTP/2 fixture exited before teardown after %d requests; CLI error: %v", requests.Load(), err)
	case <-time.After(10 * time.Second):
		testRun.Fatalf("HTTP/2 fixture did not finish writing the final response after %d requests; CLI error: %v", requests.Load(), err)
	}
	require.EqualValues(testRun, len(steps), requests.Load())
	require.EqualValues(testRun, 1, connections.Load())
	return out, err
}

type cancelHTTP2Step struct {
	route, body, status, response string
	refuse                        bool
	checkBody                     func(string) error
}

func serveCancelHTTP2(connection net.Conn, token string, steps []cancelHTTP2Step, requests *atomic.Int32, teardown <-chan struct{}, finalResponseWritten func()) error {
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(connection, preface); err != nil {
		return err
	}
	if string(preface) != http2.ClientPreface {
		return errors.New("unexpected client preface")
	}
	frames := http2.NewFramer(connection, connection)
	frames.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	if err := frames.WriteSettings(); err != nil {
		return err
	}
	completed := 0
	reply := func(stream uint32, step cancelHTTP2Step, body string) error {
		if err := replyCancelHTTP2(frames, stream, step, body); err != nil {
			return err
		}
		completed++
		if completed == len(steps) {
			finalResponseWritten()
		}
		return nil
	}
	type streamRequest struct {
		step cancelHTTP2Step
		body bytes.Buffer
	}
	streams := make(map[uint32]*streamRequest)
	for {
		frame, err := frames.ReadFrame()
		if err != nil {
			if errors.Is(err, net.ErrClosed) && completed == len(steps) {
				select {
				case <-teardown:
					return nil
				default:
				}
			}
			return err
		}
		switch typed := frame.(type) {
		case *http2.SettingsFrame:
			if !typed.IsAck() {
				if err := frames.WriteSettingsAck(); err != nil {
					return err
				}
			}
		case *http2.MetaHeadersFrame:
			index := int(requests.Add(1)) - 1
			route := typed.PseudoValue("method") + " " + typed.PseudoValue("path")
			if index >= len(steps) || route != steps[index].route {
				return fmt.Errorf("unexpected HTTP/2 request %d: %s", index+1, route)
			}
			authorized := false
			for _, field := range typed.RegularFields() {
				if field.Name == "authorization" && field.Value == "Bearer "+token {
					authorized = true
				}
			}
			if !authorized {
				return fmt.Errorf("request %d did not use the original bearer credential", index+1)
			}
			if typed.StreamEnded() {
				if err := reply(typed.StreamID, steps[index], ""); err != nil {
					return err
				}
			} else {
				streams[typed.StreamID] = &streamRequest{step: steps[index]}
			}
		case *http2.DataFrame:
			incoming := streams[typed.StreamID]
			if incoming == nil {
				return errors.New("received request data without headers")
			}
			incoming.body.Write(typed.Data())
			if typed.StreamEnded() {
				delete(streams, typed.StreamID)
				if err := reply(typed.StreamID, incoming.step, incoming.body.String()); err != nil {
					return err
				}
			}
		}
	}
}

func replyCancelHTTP2(frames *http2.Framer, stream uint32, step cancelHTTP2Step, body string) error {
	if step.checkBody != nil {
		if err := step.checkBody(body); err != nil {
			return err
		}
	} else if body != step.body {
		return fmt.Errorf("unexpected request body for %s: %q", step.route, body)
	}
	if step.refuse {
		if err := os.Setenv("JOBDB_BEARER_TOKEN", "different-token"); err != nil {
			return err
		}
		return frames.WriteRSTStream(stream, http2.ErrCodeRefusedStream)
	}
	var headers bytes.Buffer
	encoder := hpack.NewEncoder(&headers)
	if err := encoder.WriteField(hpack.HeaderField{Name: ":status", Value: step.status}); err != nil {
		return err
	}
	if err := encoder.WriteField(hpack.HeaderField{Name: "content-type", Value: "application/json"}); err != nil {
		return err
	}
	if err := frames.WriteHeaders(http2.HeadersFrameParam{StreamID: stream, BlockFragment: headers.Bytes(), EndHeaders: true, EndStream: step.response == ""}); err != nil {
		return err
	}
	if step.response == "" {
		return nil
	}
	return frames.WriteData(stream, true, []byte(step.response))
}
