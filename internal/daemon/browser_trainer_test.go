package daemon

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestBrowserTrainerDesktopBundleAndWASM(t *testing.T) {
	dir := t.TempDir()
	wasm := []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
	var compressed bytes.Buffer
	zipWASM := gzip.NewWriter(&compressed)
	if _, err := zipWASM.Write(wasm); err != nil {
		t.Fatal(err)
	}
	if err := zipWASM.Close(); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"trainer.wasm.gz": compressed.Bytes(),
		"wasm_exec.js":    []byte("/* runtime */"),
		"negatives.bin":   []byte("NEG1"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	daemon := &Daemon{opt: Options{Negatives: filepath.Join(dir, "negatives.bin")}}
	router := http.NewServeMux()
	daemon.browserTrainerRoutes(router)
	for _, accepted := range []string{"gzip", ""} {
		req := httptest.NewRequest("GET", "/wake-trainer/trainer.wasm", nil)
		req.Header.Set("Accept-Encoding", accepted)
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, req)
		expected := wasm
		if accepted == "gzip" {
			expected = compressed.Bytes()
		}
		if reply.Code != http.StatusOK || reply.Header().Get("Content-Type") != "application/wasm" ||
			reply.Header().Get("Content-Encoding") != accepted || !bytes.Equal(reply.Body.Bytes(), expected) {
			t.Fatalf("invalid WASM response for %q: %d, %v", accepted, reply.Code, reply.Header())
		}
	}
	reply := httptest.NewRecorder()
	router.ServeHTTP(reply, httptest.NewRequest("GET", "/wake-trainer/download.zip", nil))
	if reply.Code != http.StatusOK {
		t.Fatalf("bundle returned %d: %s", reply.Code, reply.Body)
	}
	z, err := zip.NewReader(bytes.NewReader(reply.Body.Bytes()), int64(reply.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"index.html", "worker.js", "trainer.css", "trainer.js", "negatives.bin", "wasm_exec.js", "start-trainer.cmd"} {
		opened, err := z.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		opened.Close()
	}
	opened, err := z.Open("trainer.wasm")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	got, err := io.ReadAll(opened)
	if err != nil || !bytes.Equal(got, wasm) {
		t.Fatalf("unexpected standalone WASM: %v, %v", got, err)
	}
}
