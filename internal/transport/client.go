package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agent-coordination/internal/coord"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Conn struct {
	BaseURL       string
	Token         string
	HTTPTransport http.RoundTripper
}

func BaseURL(value string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", errors.New("enter a server base URL without a path, credentials, query, or fragment")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || (ip != nil && ip.IsLoopback()))) {
		return "", errors.New("use HTTPS, or HTTP on loopback for local testing")
	}
	return u.Scheme + "://" + u.Host, nil
}

type bearerTransport struct {
	token     string
	transport http.RoundTripper
}

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	copy := req.Clone(req.Context())
	if b.token != "" {
		copy.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.transport.RoundTrip(copy)
}

func (c Conn) httpClient() *http.Client {
	base := c.HTTPTransport
	if base == nil {
		base = http.DefaultTransport
	}
	return &http.Client{
		Timeout:       30 * time.Second,
		Transport:     bearerTransport{token: c.Token, transport: base},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (c Conn) Connect(ctx context.Context) (*mcp.ClientSession, error) {
	server, err := BaseURL(c.BaseURL)
	if err != nil {
		return nil, err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "agentcoord", Version: Version}, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server + "/mcp", HTTPClient: c.httpClient(), DisableStandaloneSSE: true}, nil)
}

func (c Conn) Login(ctx context.Context, input Login) (coord.LoginResult, error) {
	var out coord.LoginResult
	err := c.post(ctx, "/v1/login", input, &out)
	return out, err
}

func (c Conn) Report(ctx context.Context, input coord.Observation) (coord.EnvironmentView, error) {
	var out coord.EnvironmentView
	err := c.post(ctx, "/v1/observations", input, &out)
	return out, err
}

func (c Conn) post(ctx context.Context, endpoint string, input, out any) error {
	base, err := BaseURL(c.BaseURL)
	if err != nil {
		return err
	}
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var issue problem
		if decoder.Decode(&issue) == nil && issue.Error != "" {
			return fmt.Errorf("server returned %d: %s", resp.StatusCode, issue.Error)
		}
		return fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}
	return decoder.Decode(out)
}

func (c Conn) CreateAgent(ctx context.Context, label string) (coord.AgentGrant, error) {
	var out coord.AgentGrant
	err := c.post(ctx, "/v1/agents", coord.CreateAgent{Label: label}, &out)
	return out, err
}

func (c Conn) HeartbeatAgent(ctx context.Context) (coord.AgentInfo, error) {
	var out coord.AgentInfo
	err := c.post(ctx, "/v1/agents/heartbeat", NoInput{}, &out)
	return out, err
}

func (c Conn) FinishAgent(ctx context.Context) (coord.AgentFinished, error) {
	var out coord.AgentFinished
	err := c.post(ctx, "/v1/agents/finish", NoInput{}, &out)
	return out, err
}
