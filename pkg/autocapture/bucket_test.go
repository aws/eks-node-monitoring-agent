package autocapture

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.SchemeBuilder.AddToScheme(scheme))
	return scheme
}

func autoLogDiagnostic(name, bucket string, created time.Time) *v1alpha1.NodeDiagnostic {
	return &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: v1alpha1.NodeDiagnosticSpec{
			AutoLogCapture: &v1alpha1.AutoLogCapture{Bucket: bucket},
		},
	}
}

func TestFindBucket(t *testing.T) {
	tests := []struct {
		name       string
		objects    []client.Object
		wantBucket string
	}{
		{
			// NotFound means capture is off, not an error
			name: "no NodeDiagnostics",
		},
		{
			name:       "named object returns its bucket",
			objects:    []client.Object{autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "my-bucket", time.Unix(100, 0))},
			wantBucket: "my-bucket",
		},
		{
			name:    "named object with empty bucket",
			objects: []client.Object{autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "", time.Unix(100, 0))},
		},
		{
			name: "named object without autoLogCapture",
			objects: []client.Object{
				&v1alpha1.NodeDiagnostic{
					ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.AutoLogCaptureObjectName},
					Spec: v1alpha1.NodeDiagnosticSpec{
						LogCapture: &v1alpha1.LogCapture{UploadDestination: "node"},
					},
				},
			},
		},
		{
			// The CRD rejects other names on a real cluster, but the fake client skips CEL.
			// This checks the lookup doesn't depend on that rule.
			name:    "other name with bucket is not used",
			objects: []client.Object{autoLogDiagnostic("other-name", "other-bucket", time.Unix(100, 0))},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(tc.objects...).Build()
			bucket, err := findBucket(context.Background(), c)
			require.NoError(t, err)
			assert.Equal(t, tc.wantBucket, bucket)
		})
	}
}

func TestFindBucket_GetErrorReturned(t *testing.T) {
	wantErr := errors.New("get failed")
	c := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return wantErr
			},
		}).
		Build()

	bucket, err := findBucket(context.Background(), c)
	require.Error(t, err)
	assert.ErrorIs(t, err, wantErr)
	assert.Equal(t, "", bucket)
}
