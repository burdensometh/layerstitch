package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Source interface {
	Entry(context.Context, string) (Descriptor, error)
	Open(context.Context, Descriptor) (io.ReadCloser, error)
}

type Layout struct {
	path string
}

func OpenLayout(path string) (Layout, error) {
	dir, err := filepath.Abs(path)
	if err != nil {
		return Layout{}, err
	}
	data, err := readFileMetadata(filepath.Join(dir, "oci-layout"))
	if err != nil {
		return Layout{}, err
	}
	var version struct {
		Version string `json:"imageLayoutVersion"`
	}
	if err := decode(data, &version); err != nil {
		return Layout{}, err
	}
	if version.Version != LayoutVersion {
		return Layout{}, fmt.Errorf("%w: layout version %q", ErrUnsupported, version.Version)
	}
	return Layout{path: dir}, nil
}

func readFileMetadata(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadMetadata(f)
}

func (l Layout) Entry(ctx context.Context, ref string) (Descriptor, error) {
	if err := ctx.Err(); err != nil {
		return Descriptor{}, err
	}
	data, err := readFileMetadata(filepath.Join(l.path, "index.json"))
	if err != nil {
		return Descriptor{}, err
	}
	index, err := DecodeIndex(data)
	if err != nil {
		return Descriptor{}, err
	}
	if ref == "" {
		return Describe(IndexType, data), nil
	}
	for _, d := range index.Manifests {
		if d.Annotations[RefName] == ref || string(d.Digest) == ref {
			return d, nil
		}
	}
	return Descriptor{}, fmt.Errorf("%w: layout reference %q", ErrNotFound, ref)
}

func (l Layout) Open(ctx context.Context, d Descriptor) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	// The top-level index is an entry point, not a member in blobs/sha256.
	obj, err := os.Open(filepath.Join(l.path, "blobs", "sha256", d.Digest.Hex()))
	if errors.Is(err, fs.ErrNotExist) && d.MediaType == IndexType {
		meta, readErr := readFileMetadata(filepath.Join(l.path, "index.json"))
		if readErr == nil && Match(d, meta) == nil {
			return io.NopCloser(strings.NewReader(string(meta))), nil
		}
	}
	return obj, err
}

type Registry struct {
	base       string
	repository string
	client     *http.Client
	mu         sync.RWMutex
	entry      map[Digest][]byte
}

func OpenRegistry(address, repository string) (*Registry, error) {
	target, err := url.Parse(address)
	if err != nil || target == nil || target.Host == "" || target.User != nil || target.RawQuery != "" ||
		target.Fragment != "" || target.Path != "" && target.Path != "/" {
		return nil, fmt.Errorf("invalid registry address")
	}
	ip := net.ParseIP(target.Hostname())
	if target.Scheme != "http" && target.Scheme != "https" || ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("registry requires an explicit loopback IP URL")
	}
	for _, part := range strings.Split(repository, "/") {
		if !SafeName(part) || part != strings.ToLower(part) {
			return nil, fmt.Errorf("invalid repository segment %q", part)
		}
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        16,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableCompression:  true,
	}
	r := &Registry{
		base:       strings.TrimSuffix(target.String(), "/"),
		repository: repository,
		entry:      make(map[Digest][]byte),
		client: &http.Client{
			Timeout:       2 * time.Minute,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	return r, nil
}

func (r *Registry) get(ctx context.Context, kind, value string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/v2/"+r.repository+"/"+kind+"/"+url.PathEscape(value), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if kind == "manifests" {
		req.Header.Set("Accept", IndexType+", "+ManifestType)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: registry %s %s", ErrNotFound, kind, value)
		}
		return nil, fmt.Errorf("registry %s %s: HTTP %d", kind, value, resp.StatusCode)
	}
	return resp, nil
}

func (r *Registry) Entry(ctx context.Context, ref string) (Descriptor, error) {
	if !SafeName(ref) && !Digest(ref).Valid() {
		return Descriptor{}, fmt.Errorf("registry requires a tag or sha256 digest")
	}
	resp, err := r.get(ctx, "manifests", ref)
	if err != nil {
		return Descriptor{}, err
	}
	defer resp.Body.Close()
	data, err := ReadMetadata(resp.Body)
	if err != nil {
		return Descriptor{}, err
	}
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || kind != IndexType && kind != ManifestType {
		return Descriptor{}, fmt.Errorf("%w: registry entry %q", ErrUnsupported, resp.Header.Get("Content-Type"))
	}
	d := Describe(kind, data)
	if id := resp.Header.Get("Docker-Content-Digest"); id != "" && Digest(id) != d.Digest {
		return Descriptor{}, fmt.Errorf("%w: registry digest header mismatch", ErrInvalid)
	}
	if Digest(ref).Valid() && Digest(ref) != d.Digest {
		return Descriptor{}, fmt.Errorf("%w: registry digest reference mismatch", ErrInvalid)
	}
	r.mu.Lock()
	r.entry[d.Digest] = data
	r.mu.Unlock()
	return d, nil
}

func (r *Registry) Open(ctx context.Context, d Descriptor) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	data, ok := r.entry[d.Digest]
	r.mu.RUnlock()
	if ok {
		return io.NopCloser(strings.NewReader(string(data))), nil
	}
	kind := "blobs"
	if d.MediaType == IndexType || d.MediaType == ManifestType {
		kind = "manifests"
	}
	resp, err := r.get(ctx, kind, string(d.Digest))
	if err != nil {
		return nil, err
	}
	if resp.ContentLength >= 0 && resp.ContentLength != d.Size {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: registry content length for %s", ErrInvalid, d.Digest)
	}
	return resp.Body, nil
}

func Marshal(value any) ([]byte, error) {
	return json.Marshal(value)
}
