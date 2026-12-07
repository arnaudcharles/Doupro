package backup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	dockerclient "github.com/docker/docker/client"

	"github.com/arnaudcharles/doupro/internal/docker"
)

// fakeDockerClient wires a *docker.Client to an httptest server, mirroring
// internal/docker's own fakeEngineClient test helper (not exported across
// packages, so duplicated here) — enough to exercise Candidate without a
// real daemon.
func fakeDockerClient(t *testing.T, handler http.HandlerFunc) *docker.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	host := "tcp://" + strings.TrimPrefix(server.URL, "http://")
	cli, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(host),
		dockerclient.WithVersion("1.47"),
	)
	if err != nil {
		t.Fatalf("create fake docker client: %v", err)
	}
	return docker.NewWithClient(cli, "unix:///dev/null")
}

func TestCandidateFindsSiblingWithBackupLabel(t *testing.T) {
	fixture := []container.Summary{
		{ID: "app1", Names: []string{"/app"}, Labels: map[string]string{"com.docker.compose.project": "myapp"}},
		{ID: "db1", Names: []string{"/db"}, Labels: map[string]string{
			"com.docker.compose.project": "myapp",
			LabelBackupVolume:            "myapp_db_data",
		}},
		{ID: "other1", Names: []string{"/other"}, Labels: map[string]string{
			"com.docker.compose.project": "other",
			LabelBackupVolume:            "other_data",
		}},
	}
	cli := fakeDockerClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/containers/json") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	})

	s := New(cli, nil, nil)
	target, ok, err := s.Candidate(context.Background(), "myapp")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || target.Container != "db" || target.Volume != "myapp_db_data" {
		t.Fatalf("Candidate() = %+v ok=%v, want container db (a name, not an ID) and volume myapp_db_data", target, ok)
	}
}

func TestCandidateNoneWhenNoSiblingOptsIn(t *testing.T) {
	fixture := []container.Summary{
		{ID: "app1", Names: []string{"/app"}, Labels: map[string]string{"com.docker.compose.project": "myapp"}},
	}
	cli := fakeDockerClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	})

	s := New(cli, nil, nil)
	_, ok, err := s.Candidate(context.Background(), "myapp")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected no candidate when no sibling carries the backup label")
	}
}

func TestCandidateEmptyStackIsNoop(t *testing.T) {
	s := New(nil, nil, nil)
	_, ok, err := s.Candidate(context.Background(), "")
	if err != nil || ok {
		t.Fatalf("Candidate(\"\") = ok=%v err=%v, want ok=false err=nil without calling docker", ok, err)
	}
}

func TestCandidateRejectsSeveralLabeledContainers(t *testing.T) {
	fixture := []container.Summary{
		{ID: "db1", Names: []string{"/postgres"}, Labels: map[string]string{"com.docker.compose.project": "myapp", LabelBackupVolume: "myapp_pg"}},
		{ID: "db2", Names: []string{"/redis"}, Labels: map[string]string{"com.docker.compose.project": "myapp", LabelBackupVolume: "myapp_redis"}},
	}
	cli := fakeDockerClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	})
	_, ok, err := New(cli, nil, nil).Candidate(context.Background(), "myapp")
	if err == nil || ok {
		t.Fatalf("Candidate() ok=%v err=%v, want an error naming both containers", ok, err)
	}
	if !strings.Contains(err.Error(), "postgres") || !strings.Contains(err.Error(), "redis") {
		t.Fatalf("error %q should name both labeled containers", err)
	}
}

func TestValidStackName(t *testing.T) {
	cases := map[string]bool{
		"myapp": true, "my-app_2": true, "": false, ".": false, "..": false,
		"../etc": false, "a/b": false, `a\b`: false, "a\x00b": false,
	}
	for name, want := range cases {
		if got := validStackName(name); got != want {
			t.Errorf("validStackName(%q) = %v, want %v", name, got, want)
		}
	}
}
