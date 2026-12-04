package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"agent-coordination/internal/coord"
	"agent-coordination/internal/transport"
	"agent-coordination/skills"

	"golang.org/x/term"
)

const installName = "agent-coordination"
const workspaceNotePrefix = "This installation connects to the `"
const workspaceNoteSuffix = "` workspace."

// Official templates from releases that wrote the skill to the user's home.
const skillV040Hash = "8e35e7f3886b98d7624ae4bbdd881addd2fae12a6f7e0baf1cdfea847993b327"
const skillV041Hash = "1b3b1f7920ce2e6b9957a99a528248d73188117f7246f5c862b33fe7f42ccb94"
const skillV042Hash = "687585726a4237b31800a3f9918164f613719fdefde0027a26fc6b66e8a661db"
const skillV043Hash = "7ec3b8e4c931a228333c80bb9fccb41d94e8e7d11594a131ed9d1688a2d65344"
const skillV044Hash = "05da1b1b91df2060ecc4b46281b06543651f142eff4d795f1d5c47486cfdbdde"

var workspaceSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,79}$`)

type localConfig struct {
	Server      string     `json:"server"`
	SSH         *sshConfig `json:"ssh,omitempty"`
	ProjectTags []string   `json:"project_tags,omitempty"`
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

func loadConnection(ctx context.Context, path string) (transport.Conn, func(), error) {
	config, err := loadClientConfig(path)
	if err != nil {
		return transport.Conn{}, nil, err
	}
	return config.connect(ctx)
}

func loadClientConfig(path string) (localConfig, error) {
	if path == "" {
		var err error
		path, err = configPath()
		if err != nil {
			return localConfig{}, err
		}
	}
	var config localConfig
	if err := readPrivateJSON(path, &config); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return localConfig{}, errors.New("run agentcoord setup or login in a terminal first")
		}
		return localConfig{}, err
	}
	if config.Token == "" || !config.ExpiresAt.After(time.Now()) {
		return localConfig{}, errors.New("login has expired; run agentcoord login again")
	}
	return config, nil
}

func readPrivateJSON(path string, value any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("the credentials or invitation file must be a regular file accessible only to you")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, value); err != nil {
		return errors.New("invalid credentials or invitation file")
	}
	return nil
}

func loginCommand(ctx context.Context, command string, args []string) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	server := fs.String("server", "", "coordination server URL")
	inviteFile := fs.String("invite", "", "private team invitation file for automatic SSH access")
	username := fs.String("username", "", "server-issued username; otherwise prompted")
	target := "codex"
	if command == "setup" {
		fs.StringVar(&target, "client", "codex", "codex, claude, or both")
	}
	if err := flags(command, args, fs); err != nil {
		return err
	}
	if *inviteFile != "" && *server != "" {
		return errors.New("choose either --invite or --server")
	}
	path, err := configPath()
	if err != nil {
		return err
	}
	var config localConfig
	var workspace string
	switch {
	case *inviteFile != "":
		var invite teamInvite
		if err := readPrivateJSON(*inviteFile, &invite); err != nil {
			return err
		}
		if invite.Username == "" || invite.Workspace == "" || (*username != "" && *username != invite.Username) {
			return errors.New("the invitation must name your account and workspace")
		}
		*username, workspace, config.SSH = invite.Username, invite.Workspace, &invite.SSH
		config.ProjectTags = invite.ProjectTags
	case *server != "":
		config.Server, err = transport.BaseURL(*server)
		if err != nil {
			return err
		}
	default:
		if err := readPrivateJSON(path, &config); err != nil {
			return errors.New("provide --invite or --server to connect your account")
		}
		if *username == "" {
			*username = config.Username
		}
		workspace = config.Project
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
	connection, closeConnection, err := config.connect(ctx)
	if err != nil {
		return err
	}
	defer closeConnection()
	password, err := terminalPassword(fd)
	if err != nil {
		return err
	}
	result, err := connection.Login(ctx, transport.Login{Username: strings.TrimSpace(*username), Password: string(password)})
	clear(password)
	if err != nil {
		return err
	}
	if command == "setup" && result.Role != coord.RoleAgent {
		return errors.New("setup requires an agent account; use login for a reporter")
	}
	if workspace != "" && result.Project != workspace {
		return errors.New("your account belongs to a different workspace than the invitation or saved login")
	}
	config.Server, config.LoginResult = connection.BaseURL, result
	body, err := json.Marshal(config)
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

func skillForConfig(configFile string) ([]byte, error) {
	var config localConfig
	if err := readPrivateJSON(configFile, &config); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return skills.Coordination, nil
		}
		return nil, err
	}
	if !workspaceSlug.MatchString(config.Project) {
		return nil, errors.New("invalid workspace in the saved login; log in again")
	}
	scope := "\n\n" + workspaceNotePrefix + config.Project + workspaceNoteSuffix + "\n\n"
	return bytes.Replace(skills.Coordination, []byte("\n\n"), []byte(scope), 1), nil
}

func canUpdateSkill(existing, desired []byte) bool {
	if bytes.Equal(existing, desired) || bytes.Equal(existing, skills.Coordination) {
		return true
	}
	// Remove the single workspace note added by the installer before
	// comparing with an official template. Keep any other local changes.
	separator := []byte("\n\n")
	sections := bytes.SplitN(existing, separator, 3)
	if len(sections) == 3 {
		note := string(sections[1])
		if strings.HasPrefix(note, workspaceNotePrefix) && strings.HasSuffix(note, workspaceNoteSuffix) {
			workspace := strings.TrimSuffix(strings.TrimPrefix(note, workspaceNotePrefix), workspaceNoteSuffix)
			if workspaceSlug.MatchString(workspace) {
				existing = bytes.Join([][]byte{sections[0], sections[2]}, separator)
			}
		}
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(existing))
	return hash == skillV040Hash || hash == skillV041Hash || hash == skillV042Hash || hash == skillV043Hash || hash == skillV044Hash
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
	skill, err := skillForConfig(configFile)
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
		existingSkill, err := os.ReadFile(skillPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && !canUpdateSkill(existingSkill, skill) {
			return fmt.Errorf("skill at %s has local changes; move it aside to install this copy", skillPath)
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
		if err := writePrivate(skillPath, skill); err != nil {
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
