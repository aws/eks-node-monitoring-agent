package autocapture

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
)

// findBucket returns the auto capture bucket, or "" when capture is off. It
// reads one fixed object because the CRD lets only that object set the field,
// so there is nothing to rank or tie-break.
func findBucket(ctx context.Context, c client.Reader) (string, error) {
	var nd v1alpha1.NodeDiagnostic
	if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.AutoLogCaptureObjectName}, &nd); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	if nd.Spec.AutoLogCapture == nil {
		return "", nil
	}
	return nd.Spec.AutoLogCapture.Bucket, nil
}
