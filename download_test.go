package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/klauspost/compress/zstd"
	"github.com/xmit-dev/xmit/protocol"
	"github.com/zeebo/blake3"
)

// Exercise discovery and the actual xmit/0 compressed wire format.
func serveDownload(t *testing.T, tree protocol.Node, parts func([]protocol.Hash) [][]byte) {
	t.Helper()
	bundle, err := cbor.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { encoder.Close() })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/web-publication-protocol" {
			json.NewEncoder(w).Encode(protocol.DiscoveryInfo{
				Protocols: []string{"xmit/0"}, URL: "http://" + r.Host,
			})
			return
		}
		const contentType = "application/cbor+zstd"
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != contentType {
			t.Errorf("unexpected request %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		decoder, err := zstd.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		defer decoder.Close()
		ok := protocol.Response{Success: true}
		var response any
		switch r.URL.Path {
		case "/api/0/dl/bundle":
			var req protocol.BundleDownloadRequest
			if err := cbor.NewDecoder(decoder).Decode(&req); err != nil || req.ID != "17" || req.Key != "key" || req.Domain != "site" {
				t.Errorf("invalid bundle request %+v: %v", req, err)
				return
			}
			response = protocol.BundleDownloadResponse{Response: ok, Bundle: bundle}
		case "/api/0/dl/parts":
			var req protocol.PartsDownloadRequest
			if err := cbor.NewDecoder(decoder).Decode(&req); err != nil || req.Key != "key" || req.Domain != "site" || req.MaxBytes <= 0 {
				t.Errorf("invalid parts request %+v: %v", req, err)
				return
			}
			response = protocol.PartsDownloadResponse{Response: ok, Parts: parts(req.Hashes)}
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			return
		}
		data, err := cbor.Marshal(response)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Write(encoder.EncodeAll(data, nil))
	}))
	t.Cleanup(server.Close)
	t.Setenv("XMIT_URL", server.URL)
}

func fileNode(data string) *protocol.Node {
	hash := protocol.Hash(blake3.Sum256([]byte(data)))
	return &protocol.Node{Hash: &hash}
}

func TestDownloadBatchesAndReusesLocalFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "current"), []byte("local"), 0644); err != nil {
		t.Fatal(err)
	}
	a, b, empty, local := fileNode("alpha"), fileNode("beta"), fileNode(""), fileNode("local")
	tree := protocol.Node{Children: map[string]*protocol.Node{
		"a.html": a, "b.html": b, "empty": empty, "current": local,
		"sub":       {Children: map[string]*protocol.Node{"a.html": a, "copy": local}},
		"empty-dir": {},
	}}
	var calls atomic.Int32
	serveDownload(t, tree, func(hashes []protocol.Hash) [][]byte {
		switch calls.Add(1) {
		case 1:
			if !slices.Equal(hashes, []protocol.Hash{*empty.Hash, *a.Hash, *b.Hash}) {
				t.Errorf("unexpected batch %x", hashes)
			}
			// Partial, out-of-order response. Only the empty file is left.
			return [][]byte{[]byte("beta"), []byte("alpha")}
		case 2:
			if !slices.Equal(hashes, []protocol.Hash{*empty.Hash}) {
				t.Errorf("unexpected remaining hashes %x", hashes)
			}
			return [][]byte{{}}
		default:
			t.Error("unnecessary part request")
			return nil
		}
	})
	t.Setenv("DOWNLOAD_PARALLELISM", "0")
	for range 2 {
		if err := download("key", "site", "17", dir); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("got %d parts requests, want 2", calls.Load())
	}
	for name, want := range map[string]string{
		"a.html": "alpha", "b.html": "beta", "empty": "", "current": "local",
		"sub/a.html": "alpha", "sub/copy": "local",
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Errorf("reading %s: got %q, %v, want %q", name, got, err, want)
		}
	}
	if info, err := os.Stat(filepath.Join(dir, "empty-dir")); err != nil || !info.IsDir() {
		t.Errorf("expected empty directory: %v", err)
	}
}

func TestDownloadRejectsBadParts(t *testing.T) {
	for name, parts := range map[string][][]byte{
		"empty": nil, "corrupt": {[]byte("wrong")}, "duplicate": {[]byte("new"), []byte("new")},
	} {
		t.Run(name, func(t *testing.T) {
			tree := protocol.Node{Children: map[string]*protocol.Node{"file": fileNode("new")}}
			serveDownload(t, tree, func([]protocol.Hash) [][]byte { return parts })
			dir := t.TempDir()
			path := filepath.Join(dir, "file")
			if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := download("key", "site", "17", dir); err == nil {
				t.Fatal("expected a download error")
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
				t.Fatalf("existing file changed: %q, %v", data, err)
			}
		})
	}
}

func TestDownloadMultipleBatches(t *testing.T) {
	files := make(map[string]*protocol.Node)
	contents := make(map[protocol.Hash][]byte)
	for i := range 2*downloadBatchSize + 1 {
		name := fmt.Sprintf("%03d.html", i)
		data := "<html><body>" + name + "</body></html>"
		files[name] = fileNode(data)
		contents[*files[name].Hash] = []byte(data)
	}
	var calls atomic.Int32
	serveDownload(t, protocol.Node{Children: files}, func(hashes []protocol.Hash) [][]byte {
		calls.Add(1)
		if len(hashes) > downloadBatchSize {
			t.Errorf("got %d hashes in a batch", len(hashes))
		}
		var result [][]byte
		for _, hash := range hashes {
			result = append(result, contents[hash])
		}
		return result
	})
	t.Setenv("DOWNLOAD_PARALLELISM", "2")
	dir := t.TempDir()
	if err := download("key", "site", "17", dir); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("got %d parts requests, want 3", calls.Load())
	}
	for name, node := range files {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(data, contents[*node.Hash]) {
			t.Errorf("incorrect file %s: %v", name, err)
		}
	}
}

func TestDownloadSplitsPartialBatch(t *testing.T) {
	hashes := make([]protocol.Hash, 7)
	for i := range hashes {
		hashes[i][0] = byte(i)
	}
	var calls atomic.Int32
	err := downloadBatches(hashes, 3, func(batch []protocol.Hash) ([]protocol.Hash, error) {
		if calls.Add(1) == 1 {
			if len(batch) != 7 {
				t.Errorf("initial batch had %d parts", len(batch))
			}
			return batch[1:], nil
		}
		if len(batch) != 2 {
			t.Errorf("remaining batch had %d parts, want 2", len(batch))
		}
		return nil, nil
	})
	if err != nil || calls.Load() != 4 {
		t.Fatalf("got %d requests, %v", calls.Load(), err)
	}
}

func TestDownloadRejectsInvalidPaths(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"", ".", "..", "../outside", "sub/file", "/outside"} {
		tree := protocol.Node{Children: map[string]*protocol.Node{name: fileNode("data")}}
		if err := make(downloadFiles).collect(root, &tree, "."); err == nil {
			t.Errorf("accepted invalid path %q", name)
		}
	}
}
