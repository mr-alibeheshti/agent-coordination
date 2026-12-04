package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"agent-coordination/internal/transport"
	"golang.org/x/crypto/ssh"
)

type teamInvite struct {
	Workspace   string    `json:"workspace"`
	Username    string    `json:"username"`
	ProjectTags []string  `json:"project_tags,omitempty"`
	SSH         sshConfig `json:"ssh"`
}

type sshConfig struct {
	Host       string `json:"host"`
	User       string `json:"user"`
	Port       uint16 `json:"port"`
	RemotePort uint16 `json:"remote_port"`
	HostKey    string `json:"host_key"`
	PrivateKey string `json:"private_key"`
}

var sshHostPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$`)
var sshUserPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,63}$`)

func (config sshConfig) hostPublicKey() (string, error) {
	if !sshHostPattern.MatchString(config.Host) || !sshUserPattern.MatchString(config.User) ||
		config.Port == 0 || config.RemotePort == 0 {
		return "", errors.New("invalid SSH destination in the team invitation")
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(config.HostKey))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(rest) != 0 {
		return "", errors.New("the invitation must contain a pinned Ed25519 SSH host key")
	}
	if _, err := ssh.ParsePrivateKey([]byte(config.PrivateKey)); err != nil {
		return "", errors.New("the invitation must contain a valid SSH access key")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), nil
}

func (config localConfig) connect(ctx context.Context) (transport.Conn, func(), error) {
	conn := transport.Conn{BaseURL: config.Server, Token: config.Token}
	if config.SSH == nil {
		return conn, func() {}, nil
	}

	pinnedKey, err := config.SSH.hostPublicKey()
	if err != nil {
		return transport.Conn{}, nil, err
	}
	// A private Unix socket avoids reserving a TCP port and keeps other local
	// users from reaching the team's tunnel.
	dir, err := os.MkdirTemp("/tmp", "agentcoord-")
	if err != nil {
		return transport.Conn{}, nil, err
	}
	socket, identity, knownHosts := filepath.Join(dir, "ssh.sock"), filepath.Join(dir, "key"), filepath.Join(dir, "known_hosts")
	host := config.SSH.Host
	if config.SSH.Port != 22 {
		host = fmt.Sprintf("[%s]:%d", host, config.SSH.Port)
	}
	if err := os.WriteFile(identity, []byte(config.SSH.PrivateKey), 0600); err != nil {
		_ = os.RemoveAll(dir)
		return transport.Conn{}, nil, err
	}
	if err := os.WriteFile(knownHosts, []byte(host+" "+pinnedKey+"\n"), 0600); err != nil {
		_ = os.RemoveAll(dir)
		return transport.Conn{}, nil, err
	}
	tunnelCtx, stop := context.WithCancel(ctx)
	command := exec.CommandContext(tunnelCtx, "ssh", "-F", "/dev/null", "-NT", "-i", identity,
		"-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlgorithms=ssh-ed25519",
		"-o", "UserKnownHostsFile="+knownHosts, "-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=20", "-o", "ServerAliveCountMax=2",
		"-p", fmt.Sprint(config.SSH.Port), "-l", config.SSH.User,
		"-L", fmt.Sprintf("%s:127.0.0.1:%d", socket, config.SSH.RemotePort), "--", config.SSH.Host)
	if err := command.Start(); err != nil {
		stop()
		_ = os.RemoveAll(dir)
		return transport.Conn{}, nil, fmt.Errorf("start the team SSH tunnel: %w", err)
	}
	done := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(done)
	}()
	dialer := &net.Dialer{}
	httpTransport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		IdleConnTimeout: 30 * time.Second,
	}
	closeTunnel := func() {
		httpTransport.CloseIdleConnections()
		stop()
		<-done
		_ = os.RemoveAll(dir)
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			conn.BaseURL = fmt.Sprintf("http://127.0.0.1:%d", config.SSH.RemotePort)
			conn.HTTPTransport = httpTransport
			return conn, closeTunnel, nil
		}
		select {
		case <-done:
			closeTunnel()
			return transport.Conn{}, nil, errors.New("team SSH tunnel could not connect; check your network or ask the team administrator to verify the invitation")
		case <-deadline.C:
			closeTunnel()
			return transport.Conn{}, nil, errors.New("team SSH tunnel timed out")
		case <-ctx.Done():
			closeTunnel()
			return transport.Conn{}, nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
