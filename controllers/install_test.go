package controllers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallScriptVerifiesChecksum(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	var archive bytes.Buffer
	zip := gzip.NewWriter(&archive)
	writer := tar.NewWriter(zip)
	binary := []byte("#!/bin/sh\necho ok\n")
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: "kubectl-managedjob", Mode: 0o755, Size: int64(len(binary))}))
	_, err := writer.Write(binary)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, zip.Close())
	name := fmt.Sprintf("jobs-manager-operator_1.0.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	good := fmt.Sprintf("%x  %s\n", sha256.Sum256(archive.Bytes()), name)

	tests := []struct {
		name      string
		checksums string
		cosign    string
		installs  bool
	}{
		{name: "good checksum and signature", checksums: good, cosign: "exit 0", installs: true},
		{name: "bad checksum", checksums: fmt.Sprintf("%x  %s\n", sha256.Sum256(nil), name), cosign: "exit 0"},
		{name: "bad signature", checksums: good, cosign: "exit 1"},
		{name: "bad signature from another ref", checksums: good, cosign: `case "$*" in *"--certificate-github-workflow-ref refs/heads/main"*) exit 1;; esac`, installs: false},
		{name: "edge archive not listed", checksums: "", cosign: "exit 0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, target := filepath.Join(dir, "bin"), filepath.Join(dir, "target")
			require.NoError(t, os.Mkdir(bin, 0o750))
			require.NoError(t, os.Mkdir(target, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), archive.Bytes(), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(tt.checksums), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "checksums.txt.sigstore.json"), []byte("{}"), 0o600))
			// curl serves the release files from dir.
			curl := "#!/bin/sh\nwhile [ $# -gt 0 ]; do case $1 in -o) out=$2; shift;; http*) url=$1;; esac; shift; done\ncp \"" + dir + "/${url##*/}\" \"$out\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "curl"), []byte(curl), 0o700))                           // #nosec G306 -- test stub
			require.NoError(t, os.WriteFile(filepath.Join(bin, "cosign"), []byte("#!/bin/sh\n"+tt.cosign+"\n"), 0o700)) // #nosec G306 -- test stub

			cmd := exec.Command("bash", "../scripts/install-plugin.sh", "v1.0.0")
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "INSTALL_DIR=" + target, "HOME=" + dir}
			output, err := cmd.CombinedOutput()

			if tt.installs {
				require.NoError(t, err, string(output))
				assert.FileExists(t, filepath.Join(target, "kubectl-managedjob"))
				return
			}
			assert.Error(t, err, string(output))
			assert.NoFileExists(t, filepath.Join(target, "kubectl-managedjob"))
		})
	}
}
