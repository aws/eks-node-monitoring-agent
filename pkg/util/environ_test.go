package util_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/aws/eks-node-monitoring-agent/pkg/util"
)

func TestEnvironCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		environ string
		want    int
	}{
		{name: "empty (kernel thread)", environ: "", want: 0},
		{name: "only NULs", environ: "\x00\x00\x00", want: 0},
		{name: "NUL-terminated variables", environ: "A=1\x00B=2\x00", want: 2},
		{name: "last variable without a trailing NUL", environ: "A=1\x00B=2", want: 2},
		{name: "empty entries between NULs are not counted", environ: "A=1\x00\x00B=2\x00\x00", want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, util.EnvironCount([]byte(tc.environ)))
		})
	}
}
