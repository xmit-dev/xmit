package main

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/fxamacker/cbor/v2"
	"github.com/xmit-dev/xmit/protocol"
	"github.com/zeebo/blake3"
)

const downloadBatchSize = 64

func download(key, domain, id, destination string) error {
	parallelism, err := strconv.Atoi(os.Getenv("DOWNLOAD_PARALLELISM"))
	if err != nil || parallelism < 1 {
		parallelism = 3
	}

	log.Print("🔍 Discovering endpoint…")
	discovery, err := protocol.Discover()
	if err != nil {
		return fmt.Errorf("discovering endpoint: %w", err)
	}
	log.Printf("🌐 Using URL: %s", discovery.URL)

	downloader, err := protocol.NewParallelDownloader(discovery.URL, parallelism)
	if err != nil {
		return fmt.Errorf("creating parallel downloader: %w", err)
	}

	resp, err := downloader.DownloadBundle(key, domain, id)
	if err != nil {
		return fmt.Errorf("downloading bundle: %w", err)
	}
	if !resp.Response.Success {
		return fmt.Errorf("downloading bundle, server-side: %v", resp.Response.Errors)
	}
	var node protocol.Node
	if err := cbor.Unmarshal(resp.Bundle, &node); err != nil {
		return fmt.Errorf("unmarshaling bundle: %w", err)
	}

	if err := os.MkdirAll(destination, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()

	files := make(downloadFiles)
	if err := files.collect(root, &node, "."); err != nil {
		return err
	}
	hashes, err := files.missing(root)
	if err != nil || len(hashes) == 0 {
		return err
	}

	log.Printf("🎁 Downloading %d distinct parts…", len(hashes))
	return downloadBatches(hashes, parallelism, func(batch []protocol.Hash) ([]protocol.Hash, error) {
		resp, err := downloader.DownloadParts(key, domain, batch)
		if err != nil {
			return nil, fmt.Errorf("downloading parts: %w", err)
		}
		if !resp.Success {
			return nil, fmt.Errorf("downloading parts, server-side: %v", resp.Errors)
		}
		return files.saveBatch(root, batch, resp.Parts)
	})
}

func downloadBatches(hashes []protocol.Hash, parallelism int, fetch func([]protocol.Hash) ([]protocol.Hash, error)) error {
	type result struct {
		remaining []protocol.Hash
		err       error
	}
	done := make(chan result)
	batches := slices.Collect(slices.Chunk(hashes, downloadBatchSize))
	var errs []error
	active := 0
	for len(batches) > 0 || active > 0 {
		for len(batches) > 0 && active < parallelism {
			batch := batches[0]
			batches = batches[1:]
			active++
			go func() {
				remaining, err := fetch(batch)
				done <- result{remaining, err}
			}()
		}
		r := <-done
		active--
		if r.err != nil {
			errs = append(errs, r.err)
		} else if n := len(r.remaining); n > 0 {
			// A partial response means the files were large. Split the rest
			// across available slots instead of downloading them serially.
			size := 1 + (n-1)/(parallelism-active)
			batches = slices.AppendSeq(batches, slices.Chunk(r.remaining, size))
		}
	}
	return errors.Join(errs...)
}

// A part can appear at multiple paths, including in different directories.
type downloadFiles map[protocol.Hash][]string

func (files downloadFiles) collect(root *os.Root, node *protocol.Node, dir string) error {
	if node.Hash != nil {
		return fmt.Errorf("invalid bundle directory %q", dir)
	}
	for name, child := range node.Children {
		if child == nil || !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name {
			return fmt.Errorf("invalid bundle entry %q in %q", name, dir)
		}
		path := filepath.Join(dir, name)
		if child.Hash != nil {
			if len(child.Children) != 0 {
				return fmt.Errorf("invalid bundle file %q", path)
			}
			files[*child.Hash] = append(files[*child.Hash], path)
			continue
		}
		if err := root.MkdirAll(path, 0755); err != nil {
			return err
		}
		if err := files.collect(root, child, path); err != nil {
			return err
		}
	}
	return nil
}

func (files downloadFiles) missing(root *os.Root) ([]protocol.Hash, error) {
	var hashes []protocol.Hash
	for hash, paths := range files {
		// Choose the same representative name regardless of map iteration order.
		slices.Sort(paths)
		var local []byte
		missing := paths[:0]
		for _, path := range paths {
			if data, err := root.ReadFile(path); err == nil && blake3.Sum256(data) == hash {
				local = data
			} else {
				missing = append(missing, path)
			}
		}
		if len(missing) == len(paths) {
			hashes = append(hashes, hash)
		} else if err := writePart(root, missing, local); err != nil {
			return nil, err
		}
	}

	// Keep similar files close together in the server's zstd window.
	slices.SortFunc(hashes, func(a, b protocol.Hash) int {
		x, y := files[a][0], files[b][0]
		return cmp.Or(cmp.Compare(filepath.Ext(x), filepath.Ext(y)), cmp.Compare(x, y))
	})
	return hashes, nil
}

// Match by content, never by position. Validate the full response before writing.
func (files downloadFiles) saveBatch(root *os.Root, hashes []protocol.Hash, parts [][]byte) ([]protocol.Hash, error) {
	if len(parts) == 0 {
		return nil, fmt.Errorf("no part returned for %s", files[hashes[0]][0])
	}
	wanted := make(map[protocol.Hash]bool, len(hashes))
	for _, hash := range hashes {
		wanted[hash] = true
	}
	received := make([]protocol.Hash, len(parts))
	for i, data := range parts {
		hash := protocol.Hash(blake3.Sum256(data))
		if !wanted[hash] {
			return nil, fmt.Errorf("unexpected or duplicate part %x", hash)
		}
		delete(wanted, hash)
		received[i] = hash
	}
	for i, hash := range received {
		if err := writePart(root, files[hash], parts[i]); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(hashes, func(h protocol.Hash) bool { return !wanted[h] }), nil
}

func writePart(root *os.Root, paths []string, data []byte) error {
	for _, path := range paths {
		if err := root.WriteFile(path, data, 0644); err != nil {
			return fmt.Errorf("writing file: %w", err)
		}
		log.Printf("✅ Downloaded %s", filepath.Join(root.Name(), path))
	}
	return nil
}
