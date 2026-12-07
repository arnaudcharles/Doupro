package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arnaudcharles/doupro/internal/backup"
	"github.com/arnaudcharles/doupro/internal/events"
	"github.com/arnaudcharles/doupro/internal/notifier"
	"github.com/arnaudcharles/doupro/internal/store"
	"github.com/arnaudcharles/doupro/internal/updater"
)

func TestHandleListDBSnapshotsFiltersByStackAndHidesFilePath(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, stack := range []string{"myapp", "other"} {
		if _, err := st.CreateDBSnapshot(context.Background(), store.DBSnapshotRecord{
			Stack: stack, Volume: stack + "_data", SourceContainer: stack + "-db", FilePath: "/data/backups/" + stack + "/x.tar",
			AppContainer: stack + "-app", AppImageDigest: "sha256:abc", Status: "created",
		}); err != nil {
			t.Fatal(err)
		}
	}

	resp := httptest.NewRecorder()
	handleListDBSnapshots(st)(resp, httptest.NewRequest(http.MethodGet, "/api/v1/backups?stack=myapp", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), "/data/backups") {
		t.Fatalf("response leaks the snapshot file path: %s", resp.Body.String())
	}
	var got []dbSnapshotResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Stack != "myapp" || got[0].AppContainer != "myapp-app" || got[0].SourceContainer != "myapp-db" {
		t.Fatalf("got %+v", got)
	}
}

func TestHandleRestoreDBSnapshotStatusCodes(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	logger := events.New("error")
	upd := updater.New(nil, st, logger, notifier.New(st, logger))
	upd.ConfigureBackups(nil, "/data")

	cases := []struct {
		id   string
		want int
	}{
		{"abc", http.StatusBadRequest},
		{"0", http.StatusBadRequest},
		{"42", http.StatusConflict}, // snapshots not enabled: refused, never a silent success
	}
	enabled := updater.New(nil, st, logger, notifier.New(st, logger))
	enabled.ConfigureBackups(backup.New(nil, st, logger), "/data")
	notFound := httptest.NewRequest(http.MethodPost, "/api/v1/backups/42/restore", nil)
	notFound.Header.Set("Accept", "application/json")
	notFound.SetPathValue("id", "42")
	notFoundResp := httptest.NewRecorder()
	handleRestoreDBSnapshot(enabled)(notFoundResp, notFound)
	if notFoundResp.Code != http.StatusNotFound {
		t.Errorf("unknown snapshot: status = %d, want 404", notFoundResp.Code)
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/backups/"+tc.id+"/restore", nil)
		req.Header.Set("Accept", "application/json")
		req.SetPathValue("id", tc.id)
		resp := httptest.NewRecorder()
		handleRestoreDBSnapshot(upd)(resp, req)
		if resp.Code != tc.want {
			t.Errorf("id %s: status = %d, want %d (body %s)", tc.id, resp.Code, tc.want, resp.Body.String())
		}
	}
}

func TestGeneralSettingsBackupRetention(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	logger := events.New("error")

	for body, want := range map[string]int{
		`{"backup_retention_count": 0}`:   http.StatusOK, // 0 = keep current
		`{"backup_retention_count": 12}`:  http.StatusOK,
		`{"backup_retention_count": 101}`: http.StatusBadRequest,
		`{"backup_retention_count": -1}`:  http.StatusBadRequest,
	} {
		resp := httptest.NewRecorder()
		handleSetGeneralSettings(st, logger)(resp, httptest.NewRequest(http.MethodPatch, "/api/v1/settings/general", strings.NewReader(body)))
		if resp.Code != want {
			t.Errorf("%s: status = %d, want %d (body %s)", body, resp.Code, want, resp.Body.String())
		}
	}
	n, err := st.GetDBSnapshotRetention(context.Background())
	if err != nil || n != 12 {
		t.Fatalf("retention = %d, %v; want 12", n, err)
	}
	resp := httptest.NewRecorder()
	handleGetGeneralSettings(st)(resp, httptest.NewRequest(http.MethodGet, "/api/v1/settings/general", nil))
	if !strings.Contains(resp.Body.String(), `"backup_retention_count":12`) {
		t.Fatalf("GET general settings = %s", resp.Body.String())
	}
}
