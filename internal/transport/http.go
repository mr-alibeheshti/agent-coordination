package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"agent-coordination/internal/coord"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const Version = "0.4.0"

type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type problem struct {
	Error string `json:"error"`
}

func Handler(store *coord.Store, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := store.Ping(r.Context()); err != nil {
			writeProblem(w, http.StatusServiceUnavailable, "database is unavailable")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	loginSlots := make(chan struct{}, 4)
	mux.HandleFunc("POST /v1/login", func(w http.ResponseWriter, r *http.Request) {
		var input Login
		if !readJSON(w, r, &input, 2048) {
			return
		}
		select {
		case loginSlots <- struct{}{}:
			defer func() { <-loginSlots }()
		default:
			w.Header().Set("Retry-After", "2")
			writeProblem(w, http.StatusTooManyRequests, "login is busy; retry shortly")
			return
		}
		out, err := store.Login(r.Context(), input.Username, input.Password)
		if err != nil {
			handleProblem(w, log, "login", err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})

	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		principal, err := store.Authenticate(ctx, token)
		if errors.Is(err, coord.ErrUnauthorized) {
			return nil, auth.ErrInvalidToken
		}
		if err != nil {
			log.Error("token verification failed", "error", err)
			return nil, err
		}
		return &auth.TokenInfo{UserID: principal.Address(), Scopes: []string{principal.Role},
			Extra: map[string]any{"principal": principal}}, nil
	}

	observerAuth := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		Scopes: []string{coord.RoleReporter}, AllowMissingExpiration: true,
	})
	mux.Handle("POST /v1/observations", observerAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input coord.Observation
		if !readJSON(w, r, &input, 8192) {
			return
		}
		principal := auth.TokenInfoFromContext(r.Context()).Extra["principal"].(coord.Principal)
		out, err := store.Observe(r.Context(), principal, input)
		if err != nil {
			handleProblem(w, log, "observation", err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})))

	mcpServer := NewMCP(store, log)
	httpMCP := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, Logger: log,
		MaxRequestBodyBytes: 96 << 10, PropagateRequestCancellation: true,
	})
	mcpAuth := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		Scopes: []string{coord.RoleAgent}, AllowMissingExpiration: true,
	})
	mux.Handle("POST /v1/agents", mcpAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input coord.CreateAgent
		if !readJSON(w, r, &input, 2048) {
			return
		}
		who := auth.TokenInfoFromContext(r.Context()).Extra["principal"].(coord.Principal)
		result, err := store.CreateAgent(r.Context(), who, input)
		if err != nil {
			handleProblem(w, log, "create agent", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})))
	mux.Handle("POST /v1/agents/heartbeat", mcpAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who := auth.TokenInfoFromContext(r.Context()).Extra["principal"].(coord.Principal)
		result, err := store.AgentHeartbeat(r.Context(), who)
		if err != nil {
			handleProblem(w, log, "renew agent", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})))
	mux.Handle("POST /v1/agents/finish", mcpAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who := auth.TokenInfoFromContext(r.Context()).Extra["principal"].(coord.Principal)
		result, err := store.FinishAgent(r.Context(), who)
		if err != nil {
			handleProblem(w, log, "finish agent", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})))
	mux.Handle("/mcp", mcpAuth(httpMCP))
	return http.NewCrossOriginProtection().Handler(mux)
}

func readJSON(w http.ResponseWriter, r *http.Request, out any, limit int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "request body is too large")
		} else {
			writeProblem(w, http.StatusBadRequest, "invalid JSON request")
		}
		return false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		writeProblem(w, http.StatusBadRequest, "expected one JSON object")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, out any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}

func writeProblem(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, problem{Error: message})
}

func handleProblem(w http.ResponseWriter, log *slog.Logger, name string, err error) {
	var input coord.InputError
	switch {
	case errors.Is(err, coord.ErrUnauthorized):
		writeProblem(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, coord.ErrForbidden):
		writeProblem(w, http.StatusForbidden, err.Error())
	case errors.As(err, &input):
		writeProblem(w, http.StatusBadRequest, input.Error())
	default:
		log.Error("request failed", "operation", name, "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal server error")
	}
}
