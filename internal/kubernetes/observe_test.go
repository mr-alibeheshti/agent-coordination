package kubernetes

import (
	"fmt"
	"testing"
	"time"
)

func TestOnlyCurrentAvailableReplicaSetIsReady(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name      string
		seen      int
		updated   int
		available int
		replicas  int
		want      string
	}{
		{"old generation with all pods ready", 1, 3, 3, 3, "progressing"},
		{"old pods still present", 2, 3, 3, 4, "progressing"},
		{"new pods not all available", 2, 3, 2, 3, "progressing"},
		{"target deployment available", 2, 3, 3, 3, "ready"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Appendf(nil, `{
				"metadata":{"generation":2},
				"spec":{"replicas":3,"template":{"spec":{"containers":[{"name":"api","image":"registry/core:v2"}]}}},
				"status":{"observedGeneration":%d,"replicas":%d,"updatedReplicas":%d,"availableReplicas":%d}
			}`, tc.seen, tc.replicas, tc.updated, tc.available)
			got, err := Observation(raw, "api", now)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.want || got.Revision != "registry/core:v2" || !got.ObservedAt.Equal(now) {
				t.Fatalf("unexpected observation: %+v", got)
			}
		})
	}
}
