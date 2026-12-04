package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"agent-coordination/internal/coord"
	"agent-coordination/internal/transport"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "agentcoord:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usage()
	}
	switch args[0] {
	case "serve":
		return serve(ctx, args[1:])
	case "admin":
		return admin(ctx, args[1:])
	case "login", "setup":
		return loginCommand(ctx, args[0], args[1:])
	case "install":
		return installCommand(ctx, args[1:])
	case "mcp":
		fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
		config := fs.String("config", "", "absolute path to the credentials file")
		label := fs.String("agent-label", "Coding session", "descriptive label for the temporary agent")
		if err := flags("mcp", args[1:], fs); err != nil {
			return err
		}
		client, err := loadClientConfig(*config)
		if err != nil {
			return err
		}
		connection, closeConnection, err := client.connect(ctx)
		if err != nil {
			return err
		}
		defer closeConnection()
		return transport.Bridge(ctx, connection, *label, &mcp.StdioTransport{}, client.ProjectTags...)
	case "status":
		if len(args) != 1 {
			return usage()
		}
		connection, closeConnection, err := loadConnection(ctx, "")
		if err != nil {
			return err
		}
		defer closeConnection()
		session, err := connection.Connect(ctx)
		if err != nil {
			return err
		}
		defer session.Close()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "project_status", Arguments: struct{}{}})
		if err != nil {
			return err
		}
		if result.IsError {
			if len(result.Content) != 0 {
				if body, ok := result.Content[0].(*mcp.TextContent); ok {
					return errors.New(body.Text)
				}
			}
			return errors.New("project_status failed")
		}
		return printJSON(result.StructuredContent)
	case "report":
		if len(args) != 1 {
			return usage()
		}
		return report(ctx)
	case "observe-kubernetes":
		return observeKubernetes(ctx, args[1:])
	case "-h", "--help", "help":
		fmt.Println(usage())
		return nil
	case "--version", "version":
		fmt.Println(transport.Version)
		return nil
	default:
		return usage()
	}
}

func usage() error {
	return errors.New("usage: agentcoord <serve|admin|setup|login|install|mcp|status|report|observe-kubernetes>")
}

func flags(name string, args []string, fs *flag.FlagSet) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s does not take positional arguments", name)
	}
	return nil
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8090", "HTTP listener")
	if err := flags("serve", args, fs); err != nil {
		return err
	}
	store, err := coord.Open(ctx, os.Getenv("AGENTCOORD_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	reapContext, cancelReaper := context.WithCancel(ctx)
	defer cancelReaper()
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			if err := store.ReapAgents(reapContext); err != nil && reapContext.Err() == nil {
				log.Error("could not reap expired agents", "error", err)
			}
			select {
			case <-reapContext.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	server := &http.Server{
		Handler: transport.Handler(store, log), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second,
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	finished := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		select {
		case <-finished:
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdown); err != nil {
				_ = server.Close()
			}
		}
	}()
	log.Info("server listening", "address", listener.Addr())
	err = server.Serve(listener)
	close(finished)
	<-drained
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func admin(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("use admin <migrate|project-add|user-add|user-revoke|deployment-resolve>")
	}
	command := args[0]
	fs := flag.NewFlagSet("admin "+command, flag.ContinueOnError)
	var execute func(*coord.Store) error
	switch command {
	case "migrate":
		execute = func(s *coord.Store) error { return s.Migrate(ctx) }
	case "project-add":
		project := fs.String("project", "", "project slug")
		execute = func(s *coord.Store) error { return s.AddProject(ctx, *project) }
	case "user-add":
		project := fs.String("project", "", "project slug")
		name := fs.String("name", "", "teammate's display name")
		role := fs.String("role", coord.RoleAgent, "agent or reporter")
		execute = func(s *coord.Store) error {
			creds, err := s.AddUser(ctx, *project, *name, *role)
			if err != nil {
				return err
			}
			return printJSON(creds)
		}
	case "user-revoke":
		username := fs.String("username", "", "account to disable")
		execute = func(s *coord.Store) error { return s.RevokeUser(ctx, *username) }
	case "deployment-resolve":
		project := fs.String("project", "", "project slug")
		id := fs.Int64("id", 0, "deployment request ID")
		reason := fs.String("reason", "", "evidence that the abandoned request can be cleared")
		execute = func(s *coord.Store) error {
			out, err := s.ResolveDeploy(ctx, *project, *id, *reason)
			if err != nil {
				return err
			}
			return printJSON(out)
		}
	default:
		return fmt.Errorf("unknown admin command %q", command)
	}
	if err := flags(command, args[1:], fs); err != nil {
		return err
	}
	store, err := coord.Open(ctx, os.Getenv("AGENTCOORD_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer store.Close()
	return execute(store)
}
