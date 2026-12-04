package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agent-coordination/internal/coord"
	"agent-coordination/internal/transport"
	"agent-coordination/skills"

	"golang.org/x/term"
)

const installName = "agent-coordination"

type localConfig struct {
	Server string `json:"server"`
	coord.LoginResult
}

func configPath() (string, error) {
	if value := os.Getenv("AGENTCOORD_CONFIG"); value != "" {
		return filepath.Abs(value)
	}
	home, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "agentcoord", "config.json"), nil
}

func loadConnection() (transport.Conn, error) {
	path, err := configPath()
	if err != nil {
		return transport.Conn{}, err
	}
	return loadConnectionAt(path)
}

func loadConnectionAt(path string) (transport.Conn, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return transport.Conn{}, errors.New("run agentcoord setup or login in a terminal first")
	}
	if err != nil {
		return transport.Conn{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return transport.Conn{}, errors.New("the credential file must be a regular file accessible only to you")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return transport.Conn{}, err
	}
	var config localConfig
	if err := json.Unmarshal(body, &config); err != nil {
		return transport.Conn{}, errors.New("invalid credential file; log in again")
	}
	if config.Token == "" || !config.ExpiresAt.After(time.Now()) {
		return transport.Conn{}, errors.New("login has expired; run agentcoord login again")
	}
	return transport.Conn{BaseURL: config.Server, Token: config.Token}, nil
}

func loginCommand(ctx context.Context, command string, args []string) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	server := fs.String("server", "", "coordination server URL")
	username := fs.String("username", "", "server-issued username; otherwise prompted")
	target := "codex"
	if command == "setup" {
		fs.StringVar(&target, "client", "codex", "codex, claude, or both")
	}
	if err := flags(command, args, fs); err != nil {
		return err
	}
	base, err := transport.BaseURL(*server)
	if err != nil {
		return err
	}
	if command == "setup" {
		if _, err := clients(target); err != nil {
			return err
		}
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return errors.New("run this command in an interactive terminal to enter the password")
	}
	if *username == "" {
		fmt.Fprint(os.Stderr, "Username: ")
		name, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return err
		}
		*username = strings.TrimSpace(name)
	}
	password, err := terminalPassword(fd)
	if err != nil {
		return err
	}
	result, err := (transport.Conn{BaseURL: base}).Login(ctx, transport.Login{Username: strings.TrimSpace(*username), Password: string(password)})
	clear(password)
	if err != nil {
		return err
	}
	if command == "setup" && result.Role != coord.RoleAgent {
		return errors.New("setup requires an agent account; use login for a reporter")
	}
	path, err := configPath()
	if err != nil {
		return err
	}
	body, err := json.Marshal(localConfig{Server: base, LoginResult: result})
	if err != nil {
		return err
	}
	if err := writePrivate(path, body); err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "Connected as %s (%s) to project %s.\n", result.DisplayName, result.Username, result.Project)
	if command == "setup" {
		return install(ctx, target)
	}
	return nil
}

func terminalPassword(fd int) ([]byte, error) {
	// Turn echo off before showing the prompt, including for fast paste input.
	original, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	fmt.Fprint(os.Stderr, "Password: ")
	password, readErr := term.ReadPassword(fd)
	restoreErr := term.Restore(fd, original)
	fmt.Fprintln(os.Stderr)
	if err := errors.Join(readErr, restoreErr); err != nil {
		clear(password)
		return nil, err
	}
	return password, nil
}

func installCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	target := fs.String("client", "codex", "codex, claude, or both")
	if err := flags("install", args, fs); err != nil {
		return err
	}
	return install(ctx, *target)
}

func clients(value string) ([]string, error) {
	switch value {
	case "codex", "claude":
		return []string{value}, nil
	case "both":
		return []string{"codex", "claude"}, nil
	default:
		return nil, errors.New("client must be codex, claude, or both")
	}
}

func install(ctx context.Context, target string) error {
	chosen, err := clients(target)
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	configFile, err := configPath()
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	if strings.HasPrefix(executable, filepath.Clean(os.TempDir())+string(filepath.Separator)) {
		return errors.New("build and install the binary at a permanent path before registering it")
	}
	for _, client := range chosen {
		if _, err := exec.LookPath(client); err != nil {
			return fmt.Errorf("install the %s CLI before running setup", client)
		}
	}
	for _, client := range chosen {
		skillHome := os.Getenv("CODEX_HOME")
		defaultHome := ".codex"
		var add []string
		get := []string{"mcp", "get", installName}
		if client == "claude" {
			skillHome = os.Getenv("CLAUDE_CONFIG_DIR")
			defaultHome = ".claude"
			add = []string{"mcp", "add", "--scope", "user", "--transport", "stdio", installName, "--", executable, "mcp", "--config", configFile}
		} else {
			add = []string{"mcp", "add", installName, "--", executable, "mcp", "--config", configFile}
		}
		if skillHome == "" {
			skillHome = filepath.Join(home, defaultHome)
		}
		if err := os.MkdirAll(skillHome, 0700); err != nil {
			return err
		}
		skillPath := filepath.Join(skillHome, "skills", installName, "SKILL.md")
		if existing, err := os.ReadFile(skillPath); err == nil && !bytes.Equal(existing, skills.Coordination) {
			return fmt.Errorf("skill at %s has local changes; move it aside to install this copy", skillPath)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		existing, err := exec.CommandContext(ctx, client, get...).CombinedOutput()
		if err == nil && (!bytes.Contains(existing, []byte(executable)) || !bytes.Contains(existing, []byte(configFile))) {
			return fmt.Errorf("%s already has an MCP entry named %s with a different executable or credential path", client, installName)
		}
		if err != nil {
			cmd := exec.CommandContext(ctx, client, add...)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("register %s MCP: %w", client, err)
			}
		}
		if err := writePrivate(skillPath, skills.Coordination); err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "Installed %s skill for %s. Restart the client to load it.\n", installName, client)
	}
	return nil
}

func writePrivate(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".agentcoord-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(body); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
