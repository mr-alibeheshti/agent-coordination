package kubernetes

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agent-coordination/internal/coord"
)

type deployment struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int32 `json:"replicas"`
		Paused   bool   `json:"paused"`
		Template struct {
			Spec struct {
				Containers []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		Replicas           int32 `json:"replicas"`
		UpdatedReplicas    int32 `json:"updatedReplicas"`
		AvailableReplicas  int32 `json:"availableReplicas"`
		Conditions         []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
			Reason string `json:"reason"`
		} `json:"conditions"`
	} `json:"status"`
}

func Observation(raw []byte, container string, now time.Time) (coord.Observation, error) {
	var resource deployment
	if err := json.Unmarshal(raw, &resource); err != nil {
		return coord.Observation{}, fmt.Errorf("decode Kubernetes Deployment: %w", err)
	}
	if resource.Metadata.Generation < 1 {
		return coord.Observation{}, errors.New("Deployment generation is missing")
	}
	out := coord.Observation{State: "progressing", ObservedAt: now.UTC()}
	for _, candidate := range resource.Spec.Template.Spec.Containers {
		if candidate.Name == container {
			out.Revision = candidate.Image
			break
		}
	}
	if out.Revision == "" {
		return coord.Observation{}, errors.New("specified container image was not found")
	}
	if resource.Status.ObservedGeneration < resource.Metadata.Generation {
		out.Detail = "waiting for the controller to observe the current generation"
		return out, nil
	}
	desired := int32(1)
	if resource.Spec.Replicas != nil {
		desired = *resource.Spec.Replicas
	}
	if desired == 0 {
		out.State = "unknown"
		out.Detail = "deployment is scaled to zero"
		return out, nil
	}
	if resource.Status.UpdatedReplicas == desired &&
		resource.Status.AvailableReplicas == desired && resource.Status.Replicas == desired {
		out.State = "ready"
		out.Detail = "all desired pods are updated and available"
		return out, nil
	}
	for _, condition := range resource.Status.Conditions {
		if condition.Type == "Progressing" && condition.Status == "False" && condition.Reason == "ProgressDeadlineExceeded" {
			out.State = "failed"
			out.Detail = condition.Reason
			return out, nil
		}
	}
	if resource.Spec.Paused {
		out.Detail = "rollout is paused"
		return out, nil
	}
	out.Detail = fmt.Sprintf("%d of %d desired pods updated, %d available", resource.Status.UpdatedReplicas, desired, resource.Status.AvailableReplicas)
	return out, nil
}
