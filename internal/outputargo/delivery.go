package outputargo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"sandbox-backend-service/internal/output"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// maxDeliveryDeadlineSeconds stays below the one-hour lifetime of the delivery token.
const maxDeliveryDeadlineSeconds = int64(3000)

const deliveryVolumeMount = "/mnt/workspace"

// DeliveryConfig controls where approved files go. When enabled, they are delivered into
// the owner's workspace claim and are not published to the file server's user area.
type DeliveryConfig struct {
	Enabled bool
	// ClaimName is the shared workspace claim, which the Sandbox API creates.
	ClaimName             string
	ActiveDeadlineSeconds int64
}

func (c DeliveryConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.ClaimName == "" {
		return fmt.Errorf("workspace delivery claim name is required")
	}
	if c.ActiveDeadlineSeconds <= 0 || c.ActiveDeadlineSeconds > maxDeliveryDeadlineSeconds {
		return fmt.Errorf("workspace delivery deadline must be between 1 and %d seconds", maxDeliveryDeadlineSeconds)
	}
	return nil
}

// DeliveryWorkflowName is stable within one approval attempt, so a restarted
// controller resumes the same workflow, while a retried approval gets a new one.
func DeliveryWorkflowName(outputID string, attempt int) string {
	return WorkflowName(outputID) + "-deliver-" + strconv.Itoa(attempt)
}

// BuildDeliveryWorkflow runs in the owner's namespace because a claim can only
// be mounted there. The pod receives the output-scoped delivery token, never
// the shared upload token or a controller credential.
func BuildDeliveryWorkflow(work output.ApprovalWork, token string, cfg WorkflowConfig, delivery DeliveryConfig) (*unstructured.Unstructured, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := delivery.Validate(); err != nil {
		return nil, err
	}
	if token == "" || !output.IsSafeRelativePrefix(work.Output.ReviewPrefix) {
		return nil, fmt.Errorf("delivery token and a safe review prefix are required")
	}
	limits := cfg.Limits.WithDefaults()
	labels := map[string]any{
		"app.kubernetes.io/name":             "output-argo-service",
		"sandbox-connect.tgdex.io/output-id": work.Output.ID,
		"sandbox-connect.tgdex.io/notebook":  work.Output.NotebookName,
	}
	template := map[string]any{
		"name":          "deliver",
		"metadata":      map[string]any{"labels": map[string]any{"output-stage": "deliver"}},
		"retryStrategy": map[string]any{"limit": "2", "retryPolicy": "Always"},
		"volumes": []any{map[string]any{"name": "workspace", "persistentVolumeClaim": map[string]any{
			"claimName": delivery.ClaimName}}},
		"container": map[string]any{
			"image": cfg.UploaderImage, "imagePullPolicy": "IfNotPresent",
			"command": []any{"/usr/local/bin/output-uploader"},
			"args": []any{"deliver", "--volume", deliveryVolumeMount,
				"--output-id", work.Output.ID,
				"--review-prefix", work.Output.ReviewPrefix,
				"--max-manifest-bytes", strconv.Itoa(limits.MaxManifestBytes),
				"--max-files", strconv.Itoa(limits.MaxManifestFiles),
				"--max-file-bytes", strconv.FormatInt(limits.MaxFileBytes, 10),
				"--max-output-bytes", strconv.FormatInt(limits.MaxOutputBytes, 10)},
			"env": []any{
				map[string]any{"name": "FILE_SERVICE_BASE_URL", "valueFrom": map[string]any{
					"secretKeyRef": map[string]any{"name": cfg.FileServiceSecretName, "key": "FILE_SERVICE_BASE_URL"}}},
				map[string]any{"name": "FILE_DELIVERY_TOKEN", "value": token},
			},
			"volumeMounts":    []any{map[string]any{"name": "workspace", "mountPath": deliveryVolumeMount}},
			"securityContext": restrictedContainerSecurityContext(),
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "100m", "memory": "64Mi"},
				"limits":   map[string]any{"cpu": "1", "memory": "256Mi"},
			},
		},
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata": map[string]any{
			"name":      DeliveryWorkflowName(work.Output.ID, work.Approval.AttemptCount),
			"namespace": work.Output.Namespace, "labels": labels,
		},
		"spec": map[string]any{
			"entrypoint":                   "deliver",
			"serviceAccountName":           cfg.ServiceAccountName,
			"automountServiceAccountToken": false,
			"executor":                     map[string]any{"serviceAccountName": cfg.ServiceAccountName},
			"activeDeadlineSeconds":        delivery.ActiveDeadlineSeconds,
			"ttlStrategy":                  map[string]any{"secondsAfterCompletion": cfg.TTLSecondsAfterFinished},
			"securityContext": map[string]any{
				"runAsNonRoot": true, "runAsUser": int64(1000), "runAsGroup": int64(1000),
				"fsGroup": int64(1000), "seccompProfile": map[string]any{"type": "RuntimeDefault"},
			},
			"podGC":     map[string]any{"strategy": "OnWorkflowCompletion"},
			"templates": []any{template},
		},
	}}, nil
}

// deliveryError carries the stable code and safe message stored on the approval.
type deliveryError struct {
	code, message string
	cause         error
}

func (e *deliveryError) Error() string { return e.message + ": " + e.cause.Error() }
func (e *deliveryError) Unwrap() error { return e.cause }

// reconcileDelivery replaces publication when workspace delivery is enabled.
func (c *Controller) reconcileDelivery(ctx context.Context, work output.ApprovalWork) error {
	authorization, err := c.publisher.AuthorizeDelivery(ctx, work)
	if err != nil {
		return c.failApproval(ctx, work.Output.ID, "workspace_delivery_unauthorized",
			"The approved files could not be delivered to the workspace", err)
	}
	if err := c.deliver(ctx, work, authorization.Token); err != nil {
		var failure *deliveryError
		if errors.As(err, &failure) {
			return c.failApproval(ctx, work.Output.ID, failure.code, failure.message, failure.cause)
		}
		return err
	}
	if err := c.queue.CompleteApproval(ctx, work.Output.ID, c.config.WorkerID, output.PublicationResult{
		WorkspacePrefix: work.Approval.WorkspacePrefix, ApprovedFileIDs: authorization.ApprovedFileIDs,
	}); err != nil {
		return fmt.Errorf("complete output approval: %w", err)
	}
	c.logger.Info("approved output delivered to workspace", "output_id", work.Output.ID, "namespace", work.Output.Namespace)
	return nil
}

// deliver runs the delivery workflow to completion while renewing the approval
// lease. A *deliveryError fails the approval; any other error leaves it claimed
// so that the next reconciliation resumes the same workflow.
func (c *Controller) deliver(ctx context.Context, work output.ApprovalWork, token string) error {
	workflow, err := BuildDeliveryWorkflow(work, token, c.config.Workflow, c.config.Delivery)
	if err != nil {
		return &deliveryError{"workspace_delivery_invalid", "The workspace delivery configuration is invalid", err}
	}
	client := c.kube.Resource(workflowGVR).Namespace(work.Output.Namespace)
	current, err := client.Create(ctx, workflow, metav1.CreateOptions{})
	if k8serrors.IsAlreadyExists(err) {
		current, err = client.Get(ctx, workflow.GetName(), metav1.GetOptions{})
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &deliveryError{"workspace_delivery_create_failed", "The workspace delivery could not be started", err}
	}
	c.logger.Info("workspace delivery started", "output_id", work.Output.ID,
		"namespace", work.Output.Namespace, "workflow", workflow.GetName())
	for {
		if err := verifyOutputObject(current, work.Output.ID, "workflow"); err != nil {
			return &deliveryError{"workspace_delivery_identity_mismatch", "The workspace delivery identity is invalid", err}
		}
		phase, _, _ := unstructured.NestedString(current.Object, "status", "phase")
		switch phase {
		case "Succeeded":
			return nil
		case "Failed", "Error":
			reason, _, _ := unstructured.NestedString(current.Object, "status", "message")
			return &deliveryError{"workspace_delivery_failed", "The approved files could not be delivered to the workspace",
				fmt.Errorf("workflow %s: %s", phase, reason)}
		}
		if err := c.queue.SetPublishing(ctx, work.Output.ID, c.config.WorkerID, c.config.ClaimLease); err != nil {
			return fmt.Errorf("renew approval claim during workspace delivery: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.config.PollInterval):
		}
		current, err = client.Get(ctx, workflow.GetName(), metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			return &deliveryError{"workspace_delivery_unavailable", "The approved files could not be delivered to the workspace", err}
		}
		if err != nil {
			return fmt.Errorf("get workspace delivery workflow: %w", err)
		}
	}
}
