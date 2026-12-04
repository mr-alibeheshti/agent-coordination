package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"agent-coordination/internal/coord"
	"agent-coordination/internal/kubernetes"
)

func report(ctx context.Context) error {
	connection, closeConnection, err := loadConnection(ctx, "")
	if err != nil {
		return err
	}
	defer closeConnection()
	decoder := json.NewDecoder(io.LimitReader(os.Stdin, 8193))
	decoder.DisallowUnknownFields()
	var input coord.Observation
	if err := decoder.Decode(&input); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("provide one JSON observation")
	}
	out, err := connection.Report(ctx, input)
	if err != nil {
		return err
	}
	return printJSON(out)
}

func observeKubernetes(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("observe-kubernetes", flag.ContinueOnError)
	kubeContext := fs.String("context", "", "explicit Kubernetes context")
	namespace := fs.String("namespace", "", "Kubernetes namespace")
	deployment := fs.String("deployment", "", "Deployment name")
	container := fs.String("container", "", "container name")
	service := fs.String("service", "", "coordination service identifier")
	environment := fs.String("environment", "", "coordination environment identifier")
	interval := fs.Duration("interval", 10*time.Second, "poll interval, 2 to 30 seconds")
	once := fs.Bool("once", false, "publish one observation and exit")
	if err := flags("observe-kubernetes", args, fs); err != nil {
		return err
	}
	if *kubeContext == "" || *namespace == "" || *deployment == "" || *container == "" || *service == "" || *environment == "" {
		return errors.New("context, namespace, deployment, container, service, and environment are required")
	}
	if *interval < 2*time.Second || *interval > 30*time.Second {
		return errors.New("interval must be from 2 to 30 seconds")
	}
	connection, closeConnection, err := loadConnection(ctx, "")
	if err != nil {
		return err
	}
	defer closeConnection()
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		return errors.New("kubectl is required for Kubernetes observation")
	}
	source := fmt.Sprintf("kubernetes:%s/%s/%s/%s", *kubeContext, *namespace, *deployment, *container)
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	var previousState string
	var previousRevision string
	for {
		observation, readErr := func() (coord.Observation, error) {
			call, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			raw, err := exec.CommandContext(call, kubectl, "--context", *kubeContext, "--namespace", *namespace,
				"--request-timeout=5s", "get", "deployment", "-o", "json", "--", *deployment).Output()
			if err != nil {
				return coord.Observation{}, errors.New("could not read the Kubernetes Deployment")
			}
			return kubernetes.Observation(raw, *container, time.Now())
		}()
		if readErr != nil {
			observation = coord.Observation{ObservedAt: time.Now().UTC(), State: "unknown", Detail: readErr.Error()}
		}
		observation.Service = *service
		observation.Environment = *environment
		observation.Source = source
		out, err := connection.Report(ctx, observation)
		if *once {
			if err != nil {
				return err
			}
			if err := printJSON(out); err != nil {
				return err
			}
			return readErr
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintln(os.Stderr, "publish observation:", err)
		} else if observation.State != previousState || observation.Revision != previousRevision {
			fmt.Fprintf(os.Stdout, "%s/%s %s %s\n", *service, *environment, out.State, out.Revision)
			previousState, previousRevision = observation.State, observation.Revision
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
