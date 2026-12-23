package outputdeliver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-backend-service/internal/filesconnect"
	"sandbox-backend-service/internal/output"
)

const (
	testID     = "run-1"
	testPrefix = "nha-review/users/owner/sandboxes/nb/outputs/run-1/"
)

func sum(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

type fixture struct {
	volume    string
	contents  map[string]string // served by storage
	files     []output.ManifestFile
	downloads int
	run       func() error
}

// newFixture runs the real Files Connect client against a mock API and HTTPS storage.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{volume: t.TempDir(), contents: map[string]string{"a.csv": "name,value\na,1\n", "b.csv": "x\n1\n"}}
	for _, name := range []string{"a.csv", "b.csv"} {
		f.files = append(f.files, output.ManifestFile{FileID: sum(testPrefix + "output/" + name), Path: name,
			ObjectKey: testPrefix + "output/" + name, Size: int64(len(f.contents[name])), MediaType: "text/csv", SHA256: sum(f.contents[name])})
	}
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("delivery token was sent to storage")
		}
		f.downloads++
		body, ok := f.contents[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.Redirect(w, r, "/a.csv", http.StatusFound)
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(storage.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer delivery-token" {
			http.Error(w, `{"error":{"code":"delivery_forbidden"}}`, http.StatusForbidden)
			return
		}
		base := "/v1/outputs/" + testID + "/delivery"
		if r.URL.Path == base {
			json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
				"reviewPrefix": testPrefix, "manifest": output.Manifest{Files: f.files}}})
			return
		}
		for _, file := range f.files {
			if r.URL.Path == base+"/files/"+file.FileID+"/download" {
				json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
					"url": storage.URL + "/" + file.Path, "expiresAt": time.Now().Add(time.Minute)}})
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(api.Close)
	client, err := filesconnect.NewUploadClient(filesconnect.Config{BaseURL: api.URL + "/v1", ServiceToken: "delivery-token", Timeout: time.Second * 5})
	if err != nil {
		t.Fatal(err)
	}
	f.run = func() error {
		return Deliverer{Service: client, HTTP: storage.Client()}.Run(context.Background(), f.volume, testID, testPrefix)
	}
	return f
}

func (f *fixture) folder() string { return filepath.Join(f.volume, OutputsDirectory, testID) }

func (f *fixture) assertDelivered(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(f.folder())
	if err != nil || len(entries) != len(f.files) {
		t.Fatalf("unexpected delivered files %v: %v", entries, err)
	}
	for _, file := range f.files {
		data, err := os.ReadFile(filepath.Join(f.folder(), file.Path))
		if err != nil || sum(string(data)) != file.SHA256 {
			t.Fatalf("%s was not delivered correctly: %v", file.Path, err)
		}
	}
	f.assertOnlyEntries(t, testID)
}

func (f *fixture) assertOnlyEntries(t *testing.T, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.volume, OutputsDirectory))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("outputs folder holds %v, want %v", names, want)
	}
}

func TestDeliversVerifiedFilesAndIsIdempotent(t *testing.T) {
	f := newFixture(t)
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	f.assertDelivered(t)
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	if f.downloads != 2 {
		t.Fatalf("a delivered output was downloaded again: %d downloads", f.downloads)
	}
}

func TestReplacesIncompleteFolderAndStaleStaging(t *testing.T) {
	f := newFixture(t)
	os.MkdirAll(filepath.Join(f.volume, OutputsDirectory, ".delivery-"+testID+"-123", "new"), 0o750)
	os.MkdirAll(f.folder(), 0o750)
	os.WriteFile(filepath.Join(f.folder(), "a.csv"), []byte("partial"), 0o640)
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	f.assertDelivered(t)
}

func TestFailedDeliveryLeavesNothingVisible(t *testing.T) {
	for name, breakIt := range map[string]func(*fixture){
		"changed content": func(f *fixture) { f.contents["b.csv"] = "x\n2\n" },
		"longer content":  func(f *fixture) { f.contents["b.csv"] += "2\n" },
		"truncated":       func(f *fixture) { f.contents["b.csv"] = "x" },
		"redirect":        func(f *fixture) { delete(f.contents, "b.csv") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			breakIt(f)
			err := f.run()
			if err == nil {
				t.Fatal("expected delivery to fail")
			}
			if strings.Contains(err.Error(), "https://") {
				t.Fatalf("error exposes a signed URL: %v", err)
			}
			f.assertOnlyEntries(t)
		})
	}
}

func TestRejectsUnsafeDelivery(t *testing.T) {
	t.Run("nested path", func(t *testing.T) {
		f := newFixture(t)
		f.files[0].Path, f.files[0].ObjectKey = "dir/a.csv", testPrefix+"output/dir/a.csv"
		if f.run() == nil {
			t.Fatal("nested file accepted")
		}
	})
	t.Run("path differs from key", func(t *testing.T) {
		f := newFixture(t)
		f.files[0].Path = "c.csv"
		if f.run() == nil {
			t.Fatal("mismatched path accepted")
		}
	})
	t.Run("outputs symlink", func(t *testing.T) {
		f := newFixture(t)
		os.Symlink(t.TempDir(), filepath.Join(f.volume, OutputsDirectory))
		if f.run() == nil {
			t.Fatal("symlinked outputs folder accepted")
		}
	})
	for _, id := range []string{"", "..", "../x", "a/b", ".hidden"} {
		if (Deliverer{}).Run(context.Background(), t.TempDir(), id, testPrefix) == nil {
			t.Fatalf("unsafe output ID %q accepted", id)
		}
	}
}
