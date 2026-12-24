package aws

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// Downloads run while the TUI owns the screen, so the SDK must not write to stderr.
func TestS3GetWritesNothingToStderr(t *testing.T) {
	for _, checksum := range []string{"", "AAAAAA==-3"} {
		t.Run("checksum="+checksum, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if checksum != "" {
					w.Header().Set("x-amz-checksum-crc32", checksum)
				}
				w.Header().Set("Content-Range", "bytes 0-3/4")
				w.WriteHeader(http.StatusPartialContent)
				fmt.Fprint(w, "data")
			}))
			defer srv.Close()
			dir := t.TempDir()
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
			t.Setenv("AWS_PROFILE", "")
			t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			old := os.Stderr
			os.Stderr = w
			sess := &Session{AccessKeyID: "a", SecretAccessKey: "b", SessionToken: "c", Region: "us-east-1"}
			get := func() *Session { return sess }
			_, dlErr := DownloadObject(context.Background(), get, "bucket", "us-east-1", "file.bin", dir)
			os.Stderr = old
			_ = w.Close()
			got, _ := io.ReadAll(r)
			if dlErr != nil {
				t.Fatal(dlErr)
			}
			if len(bytes.TrimSpace(got)) != 0 {
				t.Errorf("download wrote to stderr: %s", got)
			}
		})
	}
}
