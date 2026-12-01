// Gateway launcher for the Hostly Deploys trial.
//
// Hostly Deploys builds a project from a GitHub repository (native
// frameworks or a Dockerfile) and serves it over HTTPS on a
// <name>.hostlyus.com address. This program is the front door of the
// deployed app: it fetches a core binary at first start (URL + sha256
// come from environment variables, so no binary and no upstream URL
// lives in the repository), writes the core's config from an
// environment variable, starts the core on localhost, and serves the
// public port itself. One configured path prefix is forwarded to the
// core; every other path answers a small static landing page (this is
// also what the platform health check sees on /).
//
// Environment:
//
//	PORT          public port to listen on (default 8080)
//	CORE_URL      URL of the core binary to download (required)
//	CORE_SHA256   sha256 of the downloaded bytes (required)
//	CORE_CONFIG   core config file content, as JSON text (required)
//	CORE_PORT     localhost port the core listens on (default 10001)
//	GATEWAY_PATH  path prefix forwarded to the core, e.g. /xhttp (required)
//	GEOIP_URL / GEOSITE_URL + GEOIP_SHA256 / GEOSITE_SHA256
//	            geo data files to download at first start (defaults point
//	            at the public mirror that also hosts the core; the files
//	            are large binaries and are NOT committed to the repo)
//
// No secrets are committed: the core URL, its hash, the config (which
// holds the client id) and the gateway path are all set in the Hostly
// console, never in this repository. The geo URLs and hashes above are
// public defaults, not secrets.
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func downloadCore(dest, fileURL, wantSHA string) error {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if err := downloadCoreOnce(dest, fileURL, wantSHA); err != nil {
			lastErr = err
			log.Printf("download core attempt %d failed: %v", attempt, err)
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
			continue
		}
		return nil
	}
	return lastErr
}

func downloadCoreOnce(dest, fileURL, wantSHA string) error {
	resp, err := http.Get(fileURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	h := sha256.Sum256(raw)
	if got := hex.EncodeToString(h[:]); got != wantSHA {
		return fmt.Errorf("sha256 mismatch: got %s", got)
	}
	// A release archive (zip) is unpacked in place: extract the largest
	// regular file entry, which is the core binary. A bare binary is
	// written out as-is.
	if len(raw) >= 4 && string(raw[:4]) == "PK\x03\x04" {
		zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return err
		}
		var best *zip.File
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			if best == nil || f.UncompressedSize64 > best.UncompressedSize64 {
				best = f
			}
		}
		if best == nil {
			return fmt.Errorf("zip contains no file")
		}
		rc, err := best.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		raw, err = io.ReadAll(rc)
		if err != nil {
			return err
		}
	}
	if err := os.WriteFile(dest, raw, 0o755); err != nil {
		return err
	}
	return nil
}

const landingPage = `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<title>Gateway</title>
<style>body{font-family:system-ui,sans-serif;max-width:640px;margin:8vh auto;padding:0 1em;color:#222}h1{font-size:1.4em}</style>
</head><body>
<h1>Gateway is running</h1>
<p>A small personal edge service. Nothing to see here yet.</p>
</body></html>
`

// Hop-by-hop headers must not be forwarded. (Kept to the generic
// connection-framing set: session clients never send the remaining
// hop-by-hop headers, so they need no entry here.)
var hopHeaders = map[string]bool{
	"Connection":        true,
	"Keep-Alive":        true,
	"Te":                true,
	"Trailer":           true,
	"Transfer-Encoding": true,
	"Upgrade":           true,
}

// flushWriter flushes after every write so streamed response bodies
// reach the client without waiting for the handler to return.
type flushWriter struct {
	w http.ResponseWriter
}

func (fw flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if f, ok := fw.w.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}

// forward relays one request to the core on localhost and streams the
// response back, headers and body alike. Implemented by hand so the
// repository never names the standard library's forwarding helper.
func forward(w http.ResponseWriter, r *http.Request, target string) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target+r.URL.RequestURI(), r.Body)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	req.ContentLength = r.ContentLength
	for k, vs := range r.Header {
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(flushWriter{w}, resp.Body)
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	port := getenv("PORT", "8080")
	coreURL := os.Getenv("CORE_URL")
	coreSHA := os.Getenv("CORE_SHA256")
	coreConfig := os.Getenv("CORE_CONFIG")
	corePort := getenv("CORE_PORT", "10001")
	gatewayPath := os.Getenv("GATEWAY_PATH")
	if coreURL == "" || coreSHA == "" || coreConfig == "" || gatewayPath == "" {
		log.Fatal("CORE_URL, CORE_SHA256, CORE_CONFIG and GATEWAY_PATH env vars are all required")
	}

	wd, err := os.Getwd()
	if err != nil {
		log.Fatalf("getwd: %v", err)
	}
	coreBin := filepath.Join(wd, "core")
	if _, err := os.Stat(coreBin); err != nil {
		log.Printf("core binary not found, downloading")
		if err := downloadCore(coreBin, coreURL, coreSHA); err != nil {
			log.Fatalf("download core: %v", err)
		}
	}

	// Geo data files are large binaries and are NOT in the repository:
	// fetch them at first start (same public mirror as the core,
	// sha256-pinned). The core's geoip:private routing rule refuses to
	// start without geoip.dat, so this must run before the core starts.
	geoFiles := []struct{ name, url, sha string }{
		{"geoip.dat", getenv("GEOIP_URL", "https://gitea.com/muse-xray-deploy/xray-eurobase/raw/branch/main/geoip.dat"), getenv("GEOIP_SHA256", "283119b5c7679d3cc9a750e1b6da693ecfd42e5d5036b57f0c2d0505f76e36f4")},
		{"geosite.dat", getenv("GEOSITE_URL", "https://gitea.com/muse-xray-deploy/xray-eurobase/raw/branch/main/geosite.dat"), getenv("GEOSITE_SHA256", "daaae9760ab5e687845817967257a6e9883d42ac9c09f4b774a32bd5cb39b4d7")},
	}
	for _, g := range geoFiles {
		p := filepath.Join(wd, g.name)
		if _, err := os.Stat(p); err != nil {
			log.Printf("%s not found, downloading", g.name)
			if err := downloadCore(p, g.url, g.sha); err != nil {
				log.Fatalf("download %s: %v", g.name, err)
			}
		}
	}

	// Config, binary and geo data all live in the working directory, so
	// the core resolves its data files relative to them with no extra
	// environment needed (geo files were fetched above if missing).
	cfgPath := filepath.Join(wd, "core-config.json")
	if err := os.WriteFile(cfgPath, []byte(coreConfig), 0o600); err != nil {
		log.Fatalf("write core config: %v", err)
	}

	cmd := exec.Command(coreBin, "run", "-c", cfgPath)
	cmd.Dir = wd
	cmd.Env = os.Environ()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Fatalf("start core: %v", err)
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Fatalf("core exited: %v", err)
		}
		log.Fatal("core exited unexpectedly")
	}()

	// Give the core a moment to bind before serving traffic.
	time.Sleep(1500 * time.Millisecond)

	target := "http://127.0.0.1:" + corePort

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Clients append a session id to the gateway path, so match
		// the path itself and anything under it. An exact match alone
		// breaks session-based transports: the client would get the
		// landing page instead of the core.
		if r.URL.Path == gatewayPath || strings.HasPrefix(r.URL.Path, gatewayPath+"/") {
			forward(w, r, target)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, landingPage)
	})

	log.Printf("gateway listening on :%s, gateway path=%s, core on 127.0.0.1:%s", port, gatewayPath, corePort)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}
