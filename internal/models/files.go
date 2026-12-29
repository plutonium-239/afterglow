package models

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/adrg/xdg"
)

// The model files come from Hugging Face at a fixed revision. They are
// downloaded once, checked against a pinned sha256 and then read from a cache
// directory. Nothing is embedded in the binary.

const (
	// modelHost is where the model files are downloaded from.
	modelHost = "https://huggingface.co"

	// modelDownloadTimeout bounds the download of one file when the caller's
	// context has no deadline of its own.
	modelDownloadTimeout = 60 * time.Second
	// modelFileMaxBytes caps the download of one file, so a broken server
	// response cannot fill the disk. The largest model file is about 18MB.
	modelFileMaxBytes = 64 << 20
)

// pinnedFile is one file of a model with the sha256 it must have.
type pinnedFile struct {
	name   string
	sha256 string
}

// pinnedModel is a model at one revision of its Hugging Face repository.
type pinnedModel struct {
	repo     string
	revision string
	files    []pinnedFile
}

var pinnedModels = []pinnedModel{
	{
		repo:     "minishlab/blink-code-16M-int8",
		revision: "fab6ed20c9564d7c2b285cabcb977b21544bcd2c",
		files: []pinnedFile{
			{"config.json", "829feadfefd9a20c0b23995cbc0d946b49c9b52f055580576d9f305facc55280"},
			{"model.safetensors", "afaf3ca9c7b23fe7f15f2b815b3c506f2aa2440c0d0482a2d5c2e453c09aa625"},
			{"tokenizer.json", "e045b2a8f3fefb32d2a3e3a0b50ef7c9bfa019387513d80cbb17bc4368d964d1"},
		},
	},
	{
		repo:     "minishlab/shimmer",
		revision: "5340bba846fb05cd1f1b8f027f2659f5fdbf2f06",
		files: []pinnedFile{
			{"config.json", "ff7597de95369a44db1ee5e58c77528da375bbf0de27595892f4f8658f49d040"},
			{"model.safetensors", "19c678d93f5680294327eb08cd33d25c96c8393344e7097d7833cb039a187f5d"},
			{"tokenizer.json", "dbe21f216e39951df09e272ebf6627eaea54c9ccc1a3a0ea5c48ba6b6f6c0a35"},
		},
	},
}

// ModelsDir is the cache directory that holds the model files.
func ModelsDir() string {
	return filepath.Join(xdg.CacheHome, "afterglow", "models")
}

// dir is where a model's files are cached under root.
func (m pinnedModel) dir(root string) string {
	return filepath.Join(root, strings.ReplaceAll(m.repo, "/", "--"), m.revision)
}

// Models holds the two models that semantic search needs. A loaded Models
// can be used from several goroutines at once.
type Models struct {
	Dense  *DenseModel
	Sparse *SparseModel
}

// LoadModels reads the model files that EnsureModels put in dir and builds
// the tokenizers and models from them.
func LoadModels(dir string) (*Models, error) {
	denseFiles := readFiles(pinnedModels[0], dir)
	sparseFiles := readFiles(pinnedModels[1], dir)
	if err := errors.Join(denseFiles.err, sparseFiles.err); err != nil {
		return nil, err
	}
	denseTok, err := LoadTokenizer(denseFiles.tokenizer)
	if err != nil {
		return nil, fmt.Errorf("blink-code tokenizer: %w", err)
	}
	sparseTok, err := LoadTokenizer(sparseFiles.tokenizer)
	if err != nil {
		return nil, fmt.Errorf("shimmer tokenizer: %w", err)
	}
	dense, err := LoadDense(denseFiles.config, denseFiles.model, denseTok)
	if err != nil {
		return nil, fmt.Errorf("blink-code model: %w", err)
	}
	sparse, err := LoadSparse(sparseFiles.config, sparseFiles.model, sparseTok)
	if err != nil {
		return nil, fmt.Errorf("shimmer model: %w", err)
	}
	return &Models{Dense: dense, Sparse: sparse}, nil
}

type modelFiles struct {
	config, model, tokenizer []byte
	err                      error
}

func readFiles(m pinnedModel, root string) modelFiles {
	var f modelFiles
	dir := m.dir(root)
	for _, file := range []struct {
		name string
		to   *[]byte
	}{
		{"config.json", &f.config},
		{"model.safetensors", &f.model},
		{"tokenizer.json", &f.tokenizer},
	} {
		b, err := os.ReadFile(filepath.Join(dir, file.name))
		if err != nil {
			f.err = fmt.Errorf("read %s/%s: %w", m.repo, file.name, err)
			return f
		}
		*file.to = b
	}
	return f
}

// MissingModelFiles returns how many of the pinned model files are not in the
// cache with the right content and have to be downloaded.
func MissingModelFiles() (int, error) {
	return missingModelFiles(ModelsDir())
}

func missingModelFiles(root string) (int, error) {
	var missing, errs int
	for _, m := range pinnedModels {
		for _, f := range m.files {
			ok, err := fileHasHash(filepath.Join(m.dir(root), f.name), f.sha256)
			if err != nil {
				errs++
				continue
			}
			if !ok {
				missing++
			}
		}
	}
	if errs > 0 {
		return missing, fmt.Errorf("%d model files could not be checked", errs)
	}
	return missing, nil
}

// EnsureModels makes sure every pinned model file is in the cache and
// returns the cache directory. A file is used only if its sha256 matches: one
// that is missing or wrong is downloaded to a temporary file, checked, and
// renamed into place only if the check passes.
func EnsureModels(ctx context.Context) (string, error) {
	root := ModelsDir()
	var errs []error
	for _, m := range pinnedModels {
		dir := m.dir(root)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range m.files {
			path := filepath.Join(dir, f.name)
			url := modelHost + "/" + m.repo + "/resolve/" + m.revision + "/" + f.name
			if err := ensureFile(ctx, path, f.sha256, url); err != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", m.repo, f.name, err))
			}
		}
	}
	return root, errors.Join(errs...)
}

// fileHasHash reports whether path exists and has the given sha256. A file
// that cannot be read counts as wrong.
func fileHasHash(path, want string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == want, nil
}

// ensureFile makes sure path holds a file with the given sha256, downloading
// it from url when it does not.
func ensureFile(ctx context.Context, path, sha256Hex, url string) error {
	if ok, err := fileHasHash(path, sha256Hex); err == nil && ok {
		return nil
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, modelDownloadTimeout)
		defer cancel()
	}
	if err := download(ctx, path, sha256Hex, url); err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	return nil
}

func download(ctx context.Context, path, sha256Hex, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s", resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, modelFileMaxBytes)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != sha256Hex {
		return errors.New("downloaded file has the wrong sha256")
	}
	return os.Rename(tmp.Name(), path)
}
