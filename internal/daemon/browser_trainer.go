package daemon

import (
	"archive/zip"
	"compress/gzip"
	"embed"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

//go:embed ui/wake-trainer/*
var trainerUI embed.FS

func (d *Daemon) browserTrainerRoutes(mux *http.ServeMux) {
	const prefix = "/wake-trainer/"
	for _, asset := range []struct{ name, mime, route string }{
		{"index.html", "text/html; charset=utf-8", "{$}"},
		{"trainer.css", "text/css; charset=utf-8", "trainer.css"},
		{"trainer.js", "text/javascript; charset=utf-8", "trainer.js"},
		{"worker.js", "text/javascript; charset=utf-8", "worker.js"},
	} {
		body, err := trainerUI.ReadFile("ui/wake-trainer/" + asset.name)
		if err != nil {
			panic(err)
		}
		mux.HandleFunc("GET "+prefix+asset.route, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", asset.mime)
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(body)
		})
	}
	for _, asset := range []struct{ filename, route, mime string }{
		{"trainer.wasm.gz", "trainer.wasm", "application/wasm"},
		{"wasm_exec.js", "wasm_exec.js", "text/javascript; charset=utf-8"},
		{"negatives.bin", "negatives.bin", "application/octet-stream"},
	} {
		mux.HandleFunc("GET "+prefix+asset.route, func(w http.ResponseWriter, r *http.Request) {
			file, err := d.openTrainerAsset(asset.filename)
			if err != nil {
				http.Error(w, "Ресурс обучения недоступен", http.StatusServiceUnavailable)
				return
			}
			defer file.Close()
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", asset.mime)
			if asset.filename == "trainer.wasm.gz" {
				w.Header().Set("Vary", "Accept-Encoding")
				if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
					wasm, err := gzip.NewReader(file)
					if err != nil {
						http.Error(w, "Повреждён модуль обучения", http.StatusServiceUnavailable)
						return
					}
					defer wasm.Close()
					if r.Method != http.MethodHead {
						_, _ = io.Copy(w, wasm)
					}
					return
				}
				w.Header().Set("Content-Encoding", "gzip")
			}
			info, _ := file.Stat()
			http.ServeContent(w, r, asset.route, info.ModTime(), file)
		})
	}
	mux.HandleFunc("GET "+prefix+"download.zip", d.downloadTrainer)
}

func (d *Daemon) openTrainerAsset(name string) (*os.File, error) {
	path := filepath.Join(filepath.Dir(d.opt.Negatives), name)
	if name == "negatives.bin" {
		path = d.opt.Negatives
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 32<<20 {
		f.Close()
		return nil, errors.New("unsupported training asset")
	}
	if name == "negatives.bin" {
		var header [4]byte
		if _, err := f.ReadAt(header[:], 0); err != nil || string(header[:]) != "NEG1" {
			f.Close()
			return nil, errors.New("invalid negative features")
		}
	}
	return f, nil
}

func (d *Daemon) downloadTrainer(w http.ResponseWriter, r *http.Request) {
	wasmFile, err := d.openTrainerAsset("trainer.wasm.gz")
	if err != nil {
		http.Error(w, "Модуль обучения недоступен", http.StatusServiceUnavailable)
		return
	}
	defer wasmFile.Close()
	wasm, err := gzip.NewReader(wasmFile)
	if err != nil {
		http.Error(w, "Повреждён модуль обучения", http.StatusServiceUnavailable)
		return
	}
	defer wasm.Close()
	runtime, err := d.openTrainerAsset("wasm_exec.js")
	if err != nil {
		http.Error(w, "Модуль обучения недоступен", http.StatusServiceUnavailable)
		return
	}
	defer runtime.Close()
	negatives, err := d.openTrainerAsset("negatives.bin")
	if err != nil {
		http.Error(w, "Фоновые признаки недоступны", http.StatusServiceUnavailable)
		return
	}
	defer negatives.Close()

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="athena-wake-trainer.zip"`)
	if r.Method == http.MethodHead {
		return
	}
	archive := zip.NewWriter(w)
	defer archive.Close()
	add := func(name string, file io.Reader) error {
		entry, err := archive.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err == nil {
			_, err = io.Copy(entry, file)
		}
		return err
	}
	for _, name := range []string{"index.html", "trainer.css", "trainer.js", "worker.js"} {
		file, err := trainerUI.Open("ui/wake-trainer/" + name)
		if err != nil {
			return
		}
		err = add(name, file)
		file.Close()
		if err != nil {
			return
		}
	}
	for _, asset := range []struct {
		name string
		data io.Reader
	}{
		{"trainer.wasm", wasm},
		{"wasm_exec.js", runtime},
		{"negatives.bin", negatives},
		{"start-trainer.cmd", strings.NewReader(trainerLauncher)},
		{"README.txt", strings.NewReader(trainerReadme)},
	} {
		if err := add(asset.name, asset.data); err != nil {
			return
		}
	}
}

const trainerLauncher = "@echo off\r\n" +
	"cd /d \"%~dp0\"\r\n" +
	"where py >nul 2>&1\r\n" +
	"if errorlevel 1 (\r\n" +
	"  where python >nul 2>&1\r\n" +
	"  if errorlevel 1 (echo Install Python 3 and retry. & pause & exit /b 1)\r\n" +
	"  start \"Athena Wake Trainer\" python -m http.server 8765 --bind 127.0.0.1\r\n" +
	") else (\r\n" +
	"  start \"Athena Wake Trainer\" py -3 -m http.server 8765 --bind 127.0.0.1\r\n" +
	")\r\n" +
	"timeout /t 2 /nobreak >nul\r\n" +
	"start \"\" \"http://127.0.0.1:8765/?local=1\"\r\n"

const trainerReadme = `Тренажёр wake-слов Афины

Распакуйте архив в отдельную папку.
На Windows запустите start-trainer.cmd. Для запуска нужен Python 3.
На macOS или Linux запустите в этой папке:

  python3 -m http.server 8765 --bind 127.0.0.1

Откройте http://127.0.0.1:8765/?local=1 и разрешите доступ к микрофону.
Обучение идёт в браузере. Скачайте модель и импортируйте JSON в панели станции.
Чтобы остановить локальный сервер, закройте окно сервера.
`
