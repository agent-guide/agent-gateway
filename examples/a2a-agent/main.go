// Command a2a-agent runs the development-only A2A Protocol 1.0 service used
// by the HTTP Agent quick start and release smoke tests.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"iter"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	cardPath  = a2asrv.WellKnownAgentCardPath
	rpcPath   = "/a2a"
	contextID = "example-context"
)

func newExampleHandler() http.Handler {
	handler := a2asrv.NewHandler(
		a2asrv.AgentExecutorFunc(executeExample),
		a2asrv.WithCallInterceptors(exampleMethods{}),
	)
	rpc := a2asrv.NewJSONRPCHandler(handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("ok\n"))
		case r.Method == http.MethodGet && r.URL.Path == cardPath:
			serveCard(w, r)
		case r.Method == http.MethodPost && r.URL.Path == rpcPath:
			serveRPC(rpc, w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func serveCard(w http.ResponseWriter, r *http.Request) {
	card := a2a.AgentCard{
		Name:               "Agent Gateway A2A Example",
		Description:        "Development-only deterministic A2A service",
		Version:            "1.0.0",
		Capabilities:       a2a.AgentCapabilities{Streaming: true},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills: []a2a.AgentSkill{{
			ID: "echo", Name: "Echo", Description: "Returns a deterministic response",
		}},
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface("http://"+r.Host+rpcPath, a2a.TransportProtocolJSONRPC),
		},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(card)
}

func serveRPC(handler http.Handler, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(a2a.SvcParamVersion) != string(a2a.Version) {
		http.Error(w, "A2A-Version 1.0 is required", http.StatusBadRequest)
		return
	}
	// This fixture is anonymous. Rejecting ingress credential carriers makes
	// the smoke test prove that the gateway terminates VirtualKeys.
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Cookie") != "" {
		http.Error(w, "unexpected credential header", http.StatusBadRequest)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	handler.ServeHTTP(w, r)
}

type exampleMethods struct {
	a2asrv.PassthroughCallInterceptor
}

func (exampleMethods) Before(ctx context.Context, call *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	switch call.Method() {
	case "SendMessage", "SendStreamingMessage":
		// Keep the documented example context without mutating the SDK's request.
		send := *req.Payload.(*a2a.SendMessageRequest)
		if send.Message != nil {
			message := *send.Message
			message.ContextID = contextID
			send.Message = &message
			req.Payload = &send
		}
		return ctx, nil, nil
	default:
		return ctx, nil, a2a.ErrMethodNotFound
	}
}

func executeExample(ctx context.Context, execution *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		call, _ := a2asrv.CallContextFrom(ctx)
		message := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("hello from the local A2A example"))
		message.ContextID = execution.ContextID
		if call.Method() == "SendMessage" {
			message.ID = "example-message"
			yield(message, nil)
			return
		}
		message.ID = "example-stream-message"
		task := &a2a.Task{
			ID: execution.TaskID, ContextID: execution.ContextID,
			Status: a2a.TaskStatus{State: a2a.TaskStateWorking, Message: message},
		}
		if yield(task, nil) {
			yield(a2a.NewStatusUpdateEvent(execution, a2a.TaskStateCompleted, nil), nil)
		}
	}
}

func main() {
	listenAddress := flag.String("listen", "127.0.0.1:8090", "loopback listen address")
	addressFile := flag.String("write-address", "", "write the selected base URL after listening")
	flag.Parse()

	listener, err := net.Listen("tcp", *listenAddress)
	if err != nil {
		log.Fatal(err)
	}
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		log.Fatal(err)
	}
	baseURL := "http://" + net.JoinHostPort(host, port)
	if *addressFile != "" {
		if err := os.WriteFile(*addressFile, []byte(baseURL+"\n"), 0o600); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("A2A example listening at %s", baseURL)

	server := &http.Server{Handler: newExampleHandler(), ReadHeaderTimeout: 5 * time.Second}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("shutdown: %v", err)
		}
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
