package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestWatchConcurrentPodAndNodeSnapshots(t *testing.T) {
	const count = 100
	pods := corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: metav1.ListMeta{ResourceVersion: "1"}}
	nodes := corev1.NodeList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"}, ListMeta: metav1.ListMeta{ResourceVersion: "1"}}
	for i := 0; i < count; i++ {
		pods.Items = append(pods.Items, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), ResourceVersion: "1"}})
		nodes.Items = append(nodes.Items, corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("node-%d", i), ResourceVersion: "1"}})
	}

	podEvents := make(chan any, 2)
	nodeEvents := make(chan any, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("sendInitialEvents") == "true" {
			http.Error(w, "watch-list unsupported", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("watch") == "true" {
			var events <-chan any
			switch r.URL.Path {
			case "/api/v1/pods":
				events = podEvents
			case "/api/v1/nodes":
				events = nodeEvents
			default:
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			for {
				select {
				case event := <-events:
					if err := json.NewEncoder(w).Encode(event); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		}
		switch r.URL.Path {
		case "/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"gitVersion": "v1.30.0"})
		case "/api/v1/pods":
			_ = json.NewEncoder(w).Encode(pods)
		case "/api/v1/nodes":
			_ = json.NewEncoder(w).Encode(nodes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	watcher := &KubeWatcher{
		clientSet:  client,
		configPath: filepath.Join(t.TempDir(), "absent"),
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	statuses := make(chan KubeStatus)
	watcher.Watch(ctx, statuses)

	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	var previous KubeStatus
	var changedNode string
initialSnapshots:
	for {
		select {
		case status := <-statuses:
			if len(status.Pods) < len(previous.Pods) || len(status.Nodes) < len(previous.Nodes) {
				t.Fatalf("snapshot regressed: pods %d -> %d, nodes %d -> %d",
					len(previous.Pods), len(status.Pods), len(previous.Nodes), len(status.Nodes))
			}
			if changedNode != "" {
				if got := status.Nodes[changedNode].Roles; len(got) != 1 || got[0] != "worker" {
					t.Fatalf("modifying a prior snapshot changed node roles: %v", got)
				}
			} else {
				for name, node := range status.Nodes {
					changedNode = name
					node.Roles[0] = "modified"
					break
				}
			}
			if len(status.Pods) == count && len(status.Nodes) == count {
				if changedNode == "" {
					t.Fatal("no node snapshot was checked")
				}
				break initialSnapshots
			}
			previous = status
		case <-timer.C:
			t.Fatalf("timed out waiting for snapshots: got %d pods and %d nodes", len(previous.Pods), len(previous.Nodes))
		}
	}

	pod := corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "pod-0", ResourceVersion: "2"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	node := corev1.Node{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
		ObjectMeta: metav1.ObjectMeta{Name: "node-0", ResourceVersion: "2"},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	podEvents <- map[string]any{"type": "MODIFIED", "object": pod}
	nodeEvents <- map[string]any{"type": "MODIFIED", "object": node}
	pod.Name = "pod-1"
	node.Name = "node-1"
	podEvents <- map[string]any{"type": "DELETED", "object": pod}
	nodeEvents <- map[string]any{"type": "DELETED", "object": node}

	for {
		select {
		case status := <-statuses:
			_, podExists := status.Pods["pod-1"]
			_, nodeExists := status.Nodes["node-1"]
			if !podExists && !nodeExists && status.Pods["pod-0"].Status == string(corev1.PodRunning) && status.Nodes["node-0"].Ready {
				return
			}
		case <-timer.C:
			t.Fatal("timed out waiting for pod and node updates and deletions")
		}
	}
}
