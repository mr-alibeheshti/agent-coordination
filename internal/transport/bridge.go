package transport

import (
	"context"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bridgeAgent struct {
	owner   Conn
	label   string
	mu      sync.Mutex
	remote  *mcp.ClientSession
	child   Conn
	expires time.Time
	lastUse time.Time
}

func Bridge(ctx context.Context, owner Conn, label string, local mcp.Transport) error {
	agent := &bridgeAgent{owner: owner, label: label}
	first, err := agent.session(ctx)
	if err != nil {
		return err
	}
	defer agent.close()
	server := mcp.NewServer(&mcp.Implementation{Name: "agent-coordination", Version: Version},
		&mcp.ServerOptions{Instructions: instructions})
	for tool, err := range first.Tools(ctx, nil) {
		if err != nil {
			return err
		}
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			remote, err := agent.session(ctx)
			if err != nil {
				return nil, err
			}
			result, err := remote.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: req.Params.Arguments})
			if err == nil && result != nil && !result.IsError && tool.Name == "finish_agent" {
				agent.forget(remote)
			}
			return result, err
		})
	}
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	go agent.heartbeat(heartbeatCtx)
	return server.Run(ctx, local)
}

func (a *bridgeAgent) session(ctx context.Context) (*mcp.ClientSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastUse = time.Now()
	if a.remote != nil {
		if a.expires.After(time.Now()) {
			return a.remote, nil
		}
		_ = a.remote.Close()
		a.remote = nil
	}
	grant, err := a.owner.CreateAgent(ctx, a.label)
	if err != nil {
		return nil, err
	}
	next := Conn{BaseURL: a.owner.BaseURL, Token: grant.Token}
	session, err := next.Connect(ctx)
	if err != nil {
		closeTemporaryAgent(next)
		return nil, err
	}
	a.child = next
	a.remote = session
	a.expires = grant.ExpiresAt
	return a.remote, nil
}

func (a *bridgeAgent) forget(remote *mcp.ClientSession) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.remote == remote {
		a.remote = nil
		a.child = Conn{}
		_ = remote.Close()
	}
}

func (a *bridgeAgent) heartbeat(ctx context.Context) {
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		a.mu.Lock()
		child := a.child
		idle := time.Since(a.lastUse) >= 10*time.Minute
		a.mu.Unlock()
		if child.Token == "" || idle {
			continue
		}
		request, cancel := context.WithTimeout(ctx, 10*time.Second)
		info, err := child.HeartbeatAgent(request)
		cancel()
		if err == nil {
			a.mu.Lock()
			if a.child.Token == child.Token {
				a.expires = info.ExpiresAt
			}
			a.mu.Unlock()
		}
	}
}

func (a *bridgeAgent) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.remote != nil {
		_ = a.remote.Close()
	}
	if a.child.Token != "" {
		closeTemporaryAgent(a.child)
	}
}

func closeTemporaryAgent(child Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = child.FinishAgent(ctx)
}
