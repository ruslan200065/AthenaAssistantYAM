package daemon

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
)

func TestPortableModelInstallViaHTTP(t *testing.T) {
	m := &kws.Model{
		Name: "Афина", Threshold: .83,
		MLP: &kws.MLP{Sigmoid: true, Layers: []kws.MLPLayer{
			{In: kws.Ctx * kws.EmbDim, Out: 1, W: make([]float32, kws.Ctx*kws.EmbDim), B: []float32{0}},
		}},
	}
	source := newTestDaemon(t)
	target := newTestDaemon(t)
	if _, err := source.installWakeModel(m, false); err != nil {
		t.Fatal(err)
	}
	export := httptest.NewRecorder()
	source.Handler().ServeHTTP(export, httptest.NewRequest("GET", "/api/words/афина/export?format=wakeword", nil))
	if export.Code != http.StatusOK {
		t.Fatalf("export: %d %s", export.Code, export.Body.String())
	}
	for _, expected := range []int{http.StatusOK, http.StatusConflict} {
		upload := httptest.NewRequest("POST", "/api/models/import", bytes.NewReader(export.Body.Bytes()))
		upload.Header.Set("Content-Type", "application/octet-stream")
		response := httptest.NewRecorder()
		target.Handler().ServeHTTP(response, upload)
		if response.Code != expected {
			t.Fatalf("import: %d %s, want %d", response.Code, response.Body.String(), expected)
		}
	}
	if got := target.words[0].Model; got.Name != m.Name || got.Threshold != m.Threshold {
		t.Fatalf("unexpected installed model: %+v", got)
	}
	if target.det == nil || len(target.detWords) != 1 || target.detWords[0] != "афина" {
		t.Fatalf("installed classifier was not activated: %+v", target.detWords)
	}
	if asciiWakeName("афина") != "afina" {
		t.Fatal("the L09 export filename must be ASCII")
	}
}

func TestMicroWakeTrainingBundleContainsOnlyRecordings(t *testing.T) {
	d := newTestDaemon(t)
	if err := d.saveEnrollment(&enrollment{
		ID: "test", Name: "test", Takes: [][]int16{{1, 2, 3}}, Ambient: []int16{4, 5, 6},
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/words/test/training-data", nil)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	d.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("training bundle: %d %s", response.Code, response.Body.String())
	}
	z, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil || len(z.File) != 3 {
		t.Fatalf("invalid training archive: %v", err)
	}
	for _, file := range z.File {
		switch file.Name {
		case "positive/take-01.wav", "negative/ambient.wav", "README.txt":
		default:
			t.Errorf("unexpected archive entry %q", file.Name)
		}
	}
}
