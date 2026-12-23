package outputargo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"sandbox-backend-service/internal/output"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

const deliveryOutputID = "10000000-0000-0000-0000-000000000001"

type deliveryQueue struct {
	publicationQueue
	code   string
	renews int
	onSet  func(int)
}

func (q *deliveryQueue) SetPublishing(context.Context, string, string, time.Duration) error {
	q.renews++
	if q.onSet != nil {
		q.onSet(q.renews)
	}
	return nil
}
func (q *deliveryQueue) FailApproval(_ context.Context, _, _, code, _ string) error {
	q.failed, q.code = true, code
	return nil
}

// deliveryClient fails the test if an approval in workspace mode publishes to the file server.
type deliveryClient struct {
	token     string
	published *bool
}

func (c deliveryClient) Publish(context.Context, output.ApprovalWork) (output.PublicationResult, error) {
	*c.published = true
	return output.PublicationResult{WorkspacePrefix: deliveryWork().Approval.WorkspacePrefix, WorkspaceManifestKey: "manifest"}, nil
}
func (c deliveryClient) AuthorizeDelivery(context.Context, output.ApprovalWork) (output.DeliveryAuthorization, error) {
	if c.token == "" {
		return output.DeliveryAuthorization{}, errors.New("not authorized")
	}
	return output.DeliveryAuthorization{Token: c.token, ApprovedFileIDs: []string{"file-1"}}, nil
}

func deliveryWork() output.ApprovalWork {
	return output.ApprovalWork{
		Output: output.Record{ID: deliveryOutputID, Namespace: "owner-ns", NotebookName: "nb", UserID: "owner-ns",
			ReviewPrefix: "nha-review/users/owner-ns/sandboxes/nb/outputs/" + deliveryOutputID + "/"},
		Approval: output.Approval{AttemptCount: 2,
			WorkspacePrefix: "user-workspaces/users/owner-ns/outputs/" + deliveryOutputID + "/"},
	}
}

func deliveryController(queue Queue, token string, enabled bool, objects ...runtime.Object) *Controller {
	kube := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{workflowGVR: "WorkflowList"}, objects...)
	return &Controller{
		queue: queue, kube: kube, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		publisher: deliveryClient{token: token, published: new(bool)},
		config: ControllerConfig{WorkerID: "w", ClaimLease: time.Minute, PollInterval: time.Millisecond,
			Workflow: validWorkflowConfig(),
			Delivery: DeliveryConfig{Enabled: enabled, ClaimName: "workspace", ActiveDeadlineSeconds: 900}},
	}
}

func setDeliveryPhase(t *testing.T, c *Controller, phase string) {
	t.Helper()
	client := c.kube.Resource(workflowGVR).Namespace("owner-ns")
	workflow, err := client.Get(context.Background(), DeliveryWorkflowName(deliveryOutputID, 2), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("delivery workflow was not created: %v", err)
	}
	unstructured.SetNestedField(workflow.Object, phase, "status", "phase")
	if _, err := client.Update(context.Background(), workflow, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalCompletesOnlyAfterDelivery(t *testing.T) {
	for phase, wantCode := range map[string]string{"Succeeded": "", "Failed": "workspace_delivery_failed", "Error": "workspace_delivery_failed"} {
		t.Run(phase, func(t *testing.T) {
			queue := &deliveryQueue{}
			controller := deliveryController(queue, "token", true)
			// Renewal 1 is the publish step; 2 and later happen while the workflow runs.
			queue.onSet = func(n int) {
				if queue.completed || queue.failed {
					t.Fatal("approval was decided before delivery finished")
				}
				if n == 3 {
					setDeliveryPhase(t, controller, phase)
				}
			}
			if err := controller.reconcileApproval(context.Background(), deliveryWork()); err != nil {
				t.Fatal(err)
			}
			if queue.renews < 3 || queue.completed != (wantCode == "") || queue.failed != (wantCode != "") || queue.code != wantCode {
				t.Fatalf("unexpected approval outcome: %#v", queue)
			}
			if *controller.publisher.(deliveryClient).published || queue.result.WorkspaceManifestKey != "" {
				t.Fatal("workspace delivery must not publish to the file server")
			}
			if queue.completed && len(queue.result.ApprovedFileIDs) != 1 {
				t.Fatalf("approved files were not recorded: %#v", queue.result)
			}
		})
	}
}

func TestRestartedControllerResumesExistingDelivery(t *testing.T) {
	existing, err := BuildDeliveryWorkflow(deliveryWork(), "old-token", validWorkflowConfig(),
		DeliveryConfig{Enabled: true, ClaimName: "workspace", ActiveDeadlineSeconds: 900})
	if err != nil {
		t.Fatal(err)
	}
	unstructured.SetNestedField(existing.Object, "Succeeded", "status", "phase")
	queue := &deliveryQueue{}
	if err := deliveryController(queue, "token", true, existing).reconcileApproval(context.Background(), deliveryWork()); err != nil {
		t.Fatal(err)
	}
	if !queue.completed {
		t.Fatalf("existing delivery was not resumed: %#v", queue)
	}
	foreign := existing.DeepCopy()
	foreign.SetLabels(map[string]string{"sandbox-connect.tgdex.io/output-id": "other"})
	queue = &deliveryQueue{}
	if err := deliveryController(queue, "token", true, foreign).reconcileApproval(context.Background(), deliveryWork()); err != nil {
		t.Fatal(err)
	}
	if queue.completed || queue.code != "workspace_delivery_identity_mismatch" {
		t.Fatalf("foreign workflow was accepted: %#v", queue)
	}
}

func TestDeliveryDisabledPublishesAndRefusalIsReported(t *testing.T) {
	queue := &deliveryQueue{}
	controller := deliveryController(queue, "", false)
	if err := controller.reconcileApproval(context.Background(), deliveryWork()); err != nil {
		t.Fatal(err)
	}
	list, err := controller.kube.Resource(workflowGVR).Namespace("owner-ns").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(list.Items) != 0 || !queue.completed ||
		!*controller.publisher.(deliveryClient).published || queue.result.WorkspaceManifestKey != "manifest" {
		t.Fatalf("disabled delivery changed the approval flow: %v %#v", err, queue)
	}
	queue = &deliveryQueue{}
	if err := deliveryController(queue, "", true).reconcileApproval(context.Background(), deliveryWork()); err != nil {
		t.Fatal(err)
	}
	if queue.completed || queue.code != "workspace_delivery_unauthorized" {
		t.Fatalf("refused delivery was not reported: %#v", queue)
	}
}

func TestInterruptedDeliveryStaysClaimed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	queue := &deliveryQueue{onSet: func(n int) {
		if n == 2 {
			cancel()
		}
	}}
	if err := deliveryController(queue, "token", true).reconcileApproval(ctx, deliveryWork()); err == nil {
		t.Fatal("expected the interruption to be returned")
	}
	if queue.failed || queue.completed {
		t.Fatalf("interrupted delivery must be resumable: %#v", queue)
	}
}

func TestDeliveryWorkflowIsolation(t *testing.T) {
	delivery := DeliveryConfig{Enabled: true, ClaimName: "workspace", ActiveDeadlineSeconds: 900}
	workflow, err := BuildDeliveryWorkflow(deliveryWork(), "scoped-token", validWorkflowConfig(), delivery)
	if err != nil {
		t.Fatal(err)
	}
	if len(workflow.GetName()) > 63 || !strings.HasSuffix(workflow.GetName(), "-2") {
		t.Fatalf("unexpected workflow name %q", workflow.GetName())
	}
	raw, err := json.Marshal(workflow.Object["spec"])
	if err != nil {
		t.Fatal(err)
	}
	spec := string(raw)
	for _, forbidden := range []string{"envFrom", "FILE_SERVICE_TOKEN", "output-production-env", "participant", "volumeClaimTemplates"} {
		if strings.Contains(spec, forbidden) {
			t.Fatalf("delivery workflow must not contain %s", forbidden)
		}
	}
	if !strings.Contains(spec, `"claimName":"workspace"`) || !strings.Contains(spec, "scoped-token") {
		t.Fatal("delivery workflow lacks the workspace claim or scoped token")
	}
	delivery.ActiveDeadlineSeconds = 3600
	if delivery.Validate() == nil {
		t.Fatal("a deadline beyond the token lifetime must be rejected")
	}
}
