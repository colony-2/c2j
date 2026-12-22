package swfruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/colony-2/jobdb/pkg/jobdb"
)

type linkedCancelKey struct{}

type linkedCancelResponse struct {
	status     int
	unreadable bool
	attempted  bool
	capability *supersessionCapabilityResponse
}

func (h *Handle) CancelLinkedJob(ctx context.Context, request jobdb.CancelJobRequest) (uncertain bool, err error) {
	return h.cancelLinkedJob(ctx, request, &linkedCancelResponse{})
}

func (h *Handle) cancelLinkedJob(ctx context.Context, request jobdb.CancelJobRequest, observed *linkedCancelResponse) (uncertain bool, err error) {
	if request.Superseded == "" {
		return false, errors.New("linked cancellation requires a successor")
	}
	err = h.Runtime.CancelJob(context.WithValue(ctx, linkedCancelKey{}, observed), request)
	if err == nil {
		return false, nil
	}
	if observed.unreadable {
		err = fmt.Errorf("read cancel response (HTTP %d %s): %w", observed.status, http.StatusText(observed.status), err)
	}
	switch observed.status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return false, err
	}
	var transportErr *url.Error
	return observed.unreadable || errors.As(err, &transportErr) || errors.Is(err, io.ErrUnexpectedEOF) || jobdb.IsExecutionInfrastructureError(err), err
}

func (h *Handle) CancelLinkedSubmission(ctx context.Context, request jobdb.CancelJobRequest) (failure string, err error) {
	capability := &supersessionCapabilityResponse{}
	observed := &linkedCancelResponse{capability: capability}
	uncertain, err := h.cancelLinkedJob(ctx, request, observed)
	if !observed.attempted {
		switch capability.status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "capability_denied", fmt.Errorf("linked cancellation capability check denied: HTTP %d %s; no cancellation was attempted", capability.status, http.StatusText(capability.status))
		}
		if supported, known := capability.support(); known {
			if !supported {
				return "unsupported", errors.New("remote explicitly reports that it does not support linked cancellation")
			}
			return "cancel_rejected", fmt.Errorf("linked cancellation stopped before dispatch: %w", err)
		}
		if capability.status != 0 {
			return "capability_unverified", fmt.Errorf("could not establish support for linked cancellation (capability HTTP %d); no cancellation was attempted", capability.status)
		}
		return "capability_unverified", errors.New("could not establish support for linked cancellation (no usable capability response); no cancellation was attempted")
	}
	if err == nil || uncertain {
		return "", err
	}
	switch {
	case observed.status == http.StatusUnauthorized || observed.status == http.StatusForbidden:
		return "cancel_denied", fmt.Errorf("cancellation of %q denied (HTTP %d): %w", request.JobKey.JobId, observed.status, err)
	case errors.Is(err, jobdb.ErrJobSupersessionUnsupported):
		return "unsupported", fmt.Errorf("remote explicitly reports that it does not support linked cancellation: %w", err)
	default:
		return "cancel_rejected", fmt.Errorf("linked cancellation of %q rejected: %w", request.JobKey.JobId, err)
	}
}

type supersessionCapabilityResponse struct {
	status                  int
	json, complete, invalid bool
	body                    []byte
}

func (response *supersessionCapabilityResponse) support() (supported, known bool) {
	if response.status != http.StatusOK || !response.json || !response.complete || response.invalid {
		return false, false
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(response.body, &result); err != nil {
		return false, false
	}
	var value *bool
	if err := json.Unmarshal(result["supported"], &value); err != nil || value == nil {
		return false, false
	}
	return *value, true
}

type supersessionCapabilityBody struct {
	io.ReadCloser
	observed *supersessionCapabilityResponse
}

func (body *supersessionCapabilityBody) Read(data []byte) (int, error) {
	count, err := body.ReadCloser.Read(data)
	if len(body.observed.body)+count > 4096 || err != nil && err != io.EOF {
		body.observed.invalid = true
	}
	if !body.observed.invalid {
		body.observed.body = append(body.observed.body, data[:count]...)
		body.observed.complete = err == io.EOF
	}
	return count, err
}

type LinkedReadback int

const (
	LinkUnconfirmed LinkedReadback = iota
	LinkConfirmed
	LinkCompletedFirst
)

func (h *Handle) ReadLinkedCancel(ctx context.Context, oldKey jobdb.JobKey, successor string) (LinkedReadback, error) {
	current, err := h.Runtime.GetJob(ctx, oldKey)
	switch {
	case err != nil:
		return LinkUnconfirmed, err
	case current.Superseded == successor:
		return LinkConfirmed, nil
	case current.Superseded == "" && current.Status == jobdb.JobStatusCompleted:
		return LinkCompletedFirst, nil
	default:
		return LinkUnconfirmed, nil
	}
}

type cancelResponseBody struct {
	io.ReadCloser
	observed *linkedCancelResponse
}

func (body *cancelResponseBody) Read(data []byte) (int, error) {
	count, err := body.ReadCloser.Read(data)
	if err != nil && err != io.EOF {
		body.observed.unreadable = true
	}
	return count, err
}
