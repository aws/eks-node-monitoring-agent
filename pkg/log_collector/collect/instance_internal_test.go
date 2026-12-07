package collect

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The cloud-init instance-id file is read from under Root, and a file that does
// not hold an EC2 instance ID falls back to IMDS.
func TestInstanceIDSource(t *testing.T) {
	ptr := func(s string) *string { return &s }
	for _, tc := range []struct {
		name     string
		tags     []string
		hostFile *string // contents of the host file; nil means no file
		imdsDown bool    // IMDS answers instance-id with a 500
		want     *string // contents of system/instance-id.txt; nil means not written
		wantErr  string  // substring the error must contain; empty means no error
		wantIMDS int32
	}{
		{name: "valid host file: read it, no IMDS call", hostFile: ptr("i-from-file\n"), want: ptr("i-from-file\n"), wantIMDS: 0},
		{name: "host file without newline: normalised", hostFile: ptr("i-from-file"), want: ptr("i-from-file\n"), wantIMDS: 0},
		{name: "host file absent: fall back to IMDS", hostFile: nil, want: ptr("i-from-imds\n"), wantIMDS: 1},
		{name: "host file empty: fall back to IMDS", hostFile: ptr(""), want: ptr("i-from-imds\n"), wantIMDS: 1},
		{name: "non-EC2 datasource value: fall back to IMDS", hostFile: ptr("iid-datasource-none\n"), want: ptr("i-from-imds\n"), wantIMDS: 1},
		// Nodes tagged TagHybrid cannot reach IMDS, so the collector skips them entirely.
		{name: "hybrid node: write nothing, no IMDS call", tags: []string{TagHybrid}, hostFile: ptr("i-from-file\n"), want: nil, wantIMDS: 0},
		// With no usable file and no IMDS, report the error rather than writing a bad ID.
		{name: "host file absent and IMDS down: error, nothing written", hostFile: nil, imdsDown: true, want: nil, wantErr: "no such file or directory", wantIMDS: 1},
		{name: "non-EC2 datasource value and IMDS down: error, nothing written", hostFile: ptr("iid-datasource-none\n"), imdsDown: true, want: nil, wantErr: `does not hold an EC2 instance ID: "iid-datasource-none"`, wantIMDS: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var imdsHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/latest/api/token":
					w.Header().Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
					fmt.Fprint(w, "token")
				case "/latest/meta-data/instance-id":
					imdsHits.Add(1)
					if tc.imdsDown {
						http.Error(w, "unavailable", http.StatusInternalServerError)
						return
					}
					fmt.Fprint(w, "i-from-imds")
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			root, dest := t.TempDir(), t.TempDir()
			if tc.hostFile != nil {
				dir := filepath.Join(root, "var/lib/cloud/data")
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "instance-id"), []byte(*tc.hostFile), 0o644))
			}
			acc := &Accessor{
				cfg:    Config{Root: root, Destination: dest, CommandTimeout: 5 * time.Second, Tags: tc.tags},
				ctx:    context.Background(),
				logger: logr.Discard(),
				// No retries, so a failing IMDS is hit exactly once and the test stays fast.
				// Enabled explicitly so AWS_EC2_METADATA_DISABLED in the environment can't
				// turn the stub off.
				imds: imds.New(imds.Options{Endpoint: srv.URL, Retryer: awssdk.NopRetryer{}, ClientEnableState: imds.ClientEnabled}),
			}

			err := (&Instance{}).Collect(acc)
			if tc.wantErr != "" {
				// The error lands in log-capture-errors.log, so it must say why the
				// cloud-init file was not used as well as why IMDS failed.
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorContains(t, err, "failed to get instance-id metadata")
			} else {
				require.NoError(t, err)
			}

			got, readErr := os.ReadFile(filepath.Join(dest, "system/instance-id.txt"))
			if tc.want == nil {
				assert.ErrorIs(t, readErr, os.ErrNotExist, "instance-id.txt should not be written")
			} else {
				require.NoError(t, readErr)
				assert.Equal(t, *tc.want, string(got))
			}
			assert.Equal(t, tc.wantIMDS, imdsHits.Load())
		})
	}
}
