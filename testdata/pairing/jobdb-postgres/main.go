package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/pgjobdb/pkg/pgjobdb/projects"
	"github.com/colony-2/pgjobdb/pkg/pgjobdb/runtime"
	"github.com/lib/pq"
)

func initializeDatabase(ctx context.Context, operator *sql.DB, operatorDSN string) (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	role := "pairing_service_" + hex.EncodeToString(suffix[:])
	if _, err := operator.ExecContext(ctx, "CREATE ROLE "+pq.QuoteIdentifier(role)+" LOGIN"); err != nil {
		return "", fmt.Errorf("create pairing runtime role: %w", err)
	}
	if _, err := projects.InitializeWithOptions(ctx, operator, strings.Repeat("1", 64), io.Discard, projects.SupersessionOptions{RuntimeRole: role}); err != nil {
		return "", fmt.Errorf("initialize pairing database with supersession: %w", err)
	}
	return operatorDSN + " user=" + role + " password=''", nil
}

func run() error {
	if len(os.Args) != 3 || !strings.HasPrefix(os.Args[1], "host=/tmp/") {
		return fmt.Errorf("usage: %s 'host=/tmp/<private-socket> dbname=<disposable-db> ...' /tmp/<artifact-dir>", os.Args[0])
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	database, err := sql.Open("postgres", os.Args[1])
	if err != nil {
		return err
	}
	defer database.Close()
	allow := func(context.Context) error { return nil }
	runtimeDSN, err := initializeDatabase(jobdb.WithProjectAdministration(ctx, allow), database, os.Args[1])
	if err != nil {
		return err
	}
	backend, err := runtime.NewFromConfig(runtime.Config{PostgresDSN: runtimeDSN, BlobStoreURI: "blobfs://" + os.Args[2]})
	if err != nil {
		return err
	}
	defer backend.Close(context.Background())
	handler, err := remote.NewConsumerServerWithOptions(backend, remote.ServerOptions{LeaseTokenSigningKey: []byte("test-only-c2j-pairing-signing-key"), LeaseTokenAudience: "c2j-pairing"})
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ctx := jobdb.WithProjectAdministration(celltest.Context(request.Context()), allow)
		ctx = jobdb.WithJobCancellationAuthorizer(ctx, func(context.Context, jobdb.JobKey) error { return nil })
		denied := request.Header.Get("X-Pairing-Deny-Job")
		ctx = jobdb.WithJobReadAuthorizer(ctx, func(_ context.Context, key jobdb.JobKey) error {
			for _, job := range strings.Split(denied, ",") {
				if job == key.JobId {
					return jobdb.ErrCellForbidden
				}
			}
			return nil
		})
		handler.ServeHTTP(writer, request.WithContext(ctx))
	})}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	fmt.Printf("http://%s\n", listener.Addr())
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
