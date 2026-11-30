package nodes

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/nodes"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/status"
	"github.com/stretchr/testify/require"
)

// fakeHexSdk puts a hex_sdk on PATH that prints out and exits with code.
func fakeHexSdk(t *testing.T, out string, code int) {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncat <<'EOF'\n%s\nEOF\nexit %d\n", out, code)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hex_sdk"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A status the API cannot read is unknown, not a disk failure (#2289). The
// invalid output has the shape ceph_osd_list printed when a disk's OSD ids
// came back out of order.
func TestGetBlockDeviceStatusReportsUnreadableAsUnknown(t *testing.T) {
	tests := []struct {
		name string
		out  string
		code int
		want string
	}{
		{name: "healthy", out: `[ { "osd": "7","state": "ok" },{ "osd": "11","state": "ok" } ]`, want: status.Ok},
		{name: "failing disk", out: `[ { "osd": "7","state": "fail","remark": "did not pass self-assessment test" } ]`, want: "fail"},
		{name: "invalid json", out: `[ ,{ "osd": "7","state": "ok" }{ "osd": "11","state": "ok" } ]`, want: status.Unknown},
		{name: "hex_sdk fails", out: `Error`, code: 1, want: status.Unknown},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fakeHexSdk(t, test.out, test.code)
			h := &helper{}
			got := h.getBlockDeviceStatus(nodes.BlockDevice{Name: "sdd"})
			require.Equal(t, test.want, got.Current)
		})
	}
}
