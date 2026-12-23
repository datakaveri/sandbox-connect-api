package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sandbox-backend-service/internal/filesconnect"
	"sandbox-backend-service/internal/output"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestApproveOutputEnsuresOwnerWorkspace(t *testing.T) {
	const outputID = "10000000-0000-0000-0000-000000000001"
	for name, test := range map[string]struct {
		enabled   bool
		status    output.ApprovalStatus
		lookupErr error
		wantClaim bool
	}{
		"creates missing claim":      {enabled: true, status: output.ApprovalRequested, wantClaim: true},
		"workspace disabled":         {enabled: false, status: output.ApprovalRequested},
		"already approved":           {enabled: true, status: output.ApprovalApproved},
		"failure keeps the approval": {enabled: true, status: output.ApprovalRequested, lookupErr: errors.New("down")},
	} {
		t.Run(name, func(t *testing.T) {
			app := workspacePVCTestApp(test.enabled, profileNamespace("owner-ns"))
			app.env.OutputConfig = OutputConfig{Enabled: true, ApproverRoles: "cos_admin"}
			app.outputStore = &fakeOutputStore{
				record:   output.Record{ID: outputID, Namespace: "owner-ns"},
				approval: output.Approval{OutputID: outputID, Status: test.status}, getErr: test.lookupErr,
			}
			req := requestWithIdentity(http.MethodPost, "/approve", UserInfo{Sub: "admin", Roles: []string{"cos_admin"}})
			req.SetPathValue("output_id", outputID)
			req.Header.Set("Idempotency-Key", "approve-1")
			rec := httptest.NewRecorder()
			app.approveOutput(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
			}
			_, err := app.k8sClient.Dynamic.Resource(profileWorkspacePVCGVR).Namespace("owner-ns").
				Get(context.Background(), profileWorkspacePVCName, metav1.GetOptions{})
			if test.wantClaim && err != nil {
				t.Fatalf("workspace claim was not created: %v", err)
			}
			if !test.wantClaim && !k8serrors.IsNotFound(err) {
				t.Fatalf("workspace claim must not be created, got %v", err)
			}
		})
	}
}

func TestWorkspaceDeliveryHidesFileServerCopies(t *testing.T) {
	for _, delivery := range []bool{false, true} {
		app := adminOutputApp(&fakeOutputStore{}, &fakeOutputFiles{files: []filesconnect.File{{ID: "file-1", Name: "old.csv"}}})
		app.env.OutputConfig.WorkspaceDelivery = delivery
		call := func(handler http.HandlerFunc) *httptest.ResponseRecorder {
			req := requestWithIdentity(http.MethodGet, "/files", UserInfo{Sub: "user"})
			req.SetPathValue("file_id", "file-1")
			rec := httptest.NewRecorder()
			handler(rec, req)
			return rec
		}
		list := call(app.listWorkspaceFiles)
		if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "old.csv") == delivery {
			t.Fatalf("delivery=%v: unexpected list %d %s", delivery, list.Code, list.Body.String())
		}
		if delivery && !strings.Contains(list.Body.String(), `"files":[]`) {
			t.Fatalf("list must stay an empty array: %s", list.Body.String())
		}
		want := http.StatusOK
		if delivery {
			want = http.StatusNotFound
		}
		for _, handler := range []http.HandlerFunc{app.previewWorkspaceFile, app.downloadWorkspaceFile} {
			if rec := call(handler); rec.Code != want {
				t.Fatalf("delivery=%v: got %d, want %d", delivery, rec.Code, want)
			}
		}
	}
}
