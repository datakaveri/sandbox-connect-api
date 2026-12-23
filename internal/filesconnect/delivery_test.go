package filesconnect

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sandbox-backend-service/internal/output"
)

func TestAuthorizeDeliverySendsApprovalAndValidatesResult(t *testing.T) {
	const prefix = "nha-review/users/user-1/sandboxes/nb/outputs/run-1/"
	manifest := `{"files":[{"fileId":"file-1","path":"result.csv","objectKey":"` + prefix + `output/result.csv","size":2,"mediaType":"text/csv","sha256":"` + strings.Repeat("0", 64) + `"}]}`
	work := output.ApprovalWork{
		Output: output.Record{ID: "run-1", UserID: "user-1", ReviewPrefix: prefix,
			ReviewManifestKey: prefix + "manifest.json", OutputManifest: json.RawMessage(manifest)},
		Approval: output.Approval{WorkspacePrefix: "user-workspaces/users/user-1/outputs/run-1/"},
	}
	for name, test := range map[string]struct {
		data string
		ok   bool
	}{
		"valid":         {`{"deliveryToken":"scoped","approvedFileIds":["file-1"]}`, true},
		"missing token": {`{"approvedFileIds":["file-1"]}`, false},
		"other files":   {`{"deliveryToken":"scoped","approvedFileIds":["file-2"]}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/outputs/run-1/authorize-delivery" ||
					r.Header.Get("Authorization") != "Bearer publisher" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Error(err)
				}
				// Files Connect rejects missing and unknown fields.
				for _, key := range []string{"outputId", "ownerId", "reviewDatabankId", "workspaceDatabankId",
					"reviewPrefix", "reviewManifestKey", "workspacePrefix", "files"} {
					if _, exists := body[key]; !exists {
						t.Errorf("request lacks %s", key)
					}
				}
				if len(body) != 8 {
					t.Errorf("unexpected request fields: %v", body)
				}
				fmt.Fprintf(w, `{"success":true,"data":%s}`, test.data)
			}))
			defer server.Close()
			client, err := NewClient(Config{BaseURL: server.URL + "/v1", ServiceToken: "publisher",
				ReviewDatabankID: "review", WorkspaceDatabankID: "workspace", Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			authorization, err := client.AuthorizeDelivery(context.Background(), work)
			if (err == nil) != test.ok || (test.ok && authorization.Token != "scoped") {
				t.Fatalf("unexpected result %#v: %v", authorization, err)
			}
		})
	}
}
