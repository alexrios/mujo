package objectcas

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mujo/internal/cas"
)

// S3Client is a zero-dependency pure-Go S3-compatible HTTP client with AWS SigV4.
type S3Client struct {
	Endpoint  string
	Bucket    string
	AccessKey string
	SecretKey string
	Region    string
	SigV4     bool
	HTTP      *http.Client

	BytesUp   atomic.Uint64
	BytesDown atomic.Uint64
	Requests  atomic.Uint64
	S3Heads   atomic.Uint64
	S3Gets    atomic.Uint64
	S3Puts    atomic.Uint64
}

func NewS3Client(endpoint, bucket, accessKey, secretKey string, sigV4 bool) *S3Client {
	return &S3Client{
		Endpoint:  strings.TrimRight(endpoint, "/"),
		Bucket:    bucket,
		AccessKey: accessKey,
		SecretKey: secretKey,
		Region:    "us-east-1",
		SigV4:     sigV4,
		HTTP:      &http.Client{Timeout: 30 * time.Second},
	}
}

func hmacSHA256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

func (c *S3Client) signV4(req *http.Request, body []byte) {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])

	u := req.URL
	host := u.Host
	canonicalURI := u.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", host, payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, u.RawQuery, canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.Region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+c.SecretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.Region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.AccessKey, scope, signedHeaders, sig,
	))
}

func (c *S3Client) objURL(key string) string {
	return fmt.Sprintf("%s/%s/%s", c.Endpoint, url.PathEscape(c.Bucket), strings.TrimLeft(key, "/"))
}

func (c *S3Client) Put(key string, data []byte) error {
	req, err := http.NewRequest(http.MethodPut, c.objURL(key), bytes.NewReader(data))
	if err != nil {
		return err
	}
	if c.SigV4 {
		c.signV4(req, data)
	}
	c.Requests.Add(1)
	c.S3Puts.Add(1)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("S3 PUT %s: HTTP %d", key, resp.StatusCode)
	}
	c.BytesUp.Add(uint64(len(data)))
	return nil
}

func (c *S3Client) Get(key string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, c.objURL(key), nil)
	if err != nil {
		return nil, err
	}
	if c.SigV4 {
		c.signV4(req, nil)
	}
	c.Requests.Add(1)
	c.S3Gets.Add(1)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("S3 GET %s: HTTP %d", key, resp.StatusCode)
	}
	c.BytesDown.Add(uint64(len(data)))
	return data, nil
}

func (c *S3Client) Head(key string) (bool, error) {
	req, err := http.NewRequest(http.MethodHead, c.objURL(key), nil)
	if err != nil {
		return false, err
	}
	if c.SigV4 {
		c.signV4(req, nil)
	}
	c.Requests.Add(1)
	c.S3Heads.Add(1)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode >= 300 {
		return false, fmt.Errorf("S3 HEAD %s: HTTP %d", key, resp.StatusCode)
	}
	return true, nil
}

// ObjectCASMetrics reports S3 RPC counts and NVMe pack-cache hit/miss telemetry (Hyp #3A).
type ObjectCASMetrics struct {
	S3Heads     uint64 `json:"s3_heads"`
	S3Gets      uint64 `json:"s3_gets"`
	S3Puts      uint64 `json:"s3_puts"`
	CacheHits   uint64 `json:"cache_hits"`
	CacheMisses uint64 `json:"cache_misses"`
	BytesUp     uint64 `json:"bytes_up"`
	BytesDown   uint64 `json:"bytes_down"`
}

// ObjectCASStore syncs packfiles, index, and manifests between a LocalCAS cache
// and an S3-compatible object store using pack-granular fetch, optional NVMe
// PackCacheDir, and an in-memory knownPacks set (Hyp #3A).
type ObjectCASStore struct {
	Local         *cas.LocalCAS
	S3            *S3Client
	PackCacheDir  string
	UploadWorkers int

	mu         sync.RWMutex
	knownPacks map[string]struct{}

	CacheHits   atomic.Uint64
	CacheMisses atomic.Uint64
}

func NewObjectCASStore(localDir string, s3 *S3Client) *ObjectCASStore {
	return NewObjectCASStoreWithCache(localDir, s3, "")
}

func NewObjectCASStoreWithCache(localDir string, s3 *S3Client, packCacheDir string) *ObjectCASStore {
	st := &ObjectCASStore{
		Local:         cas.NewLocalCAS(localDir),
		S3:            s3,
		PackCacheDir:  packCacheDir,
		UploadWorkers: 4,
		knownPacks:    make(map[string]struct{}),
	}
	if packCacheDir != "" {
		_ = os.MkdirAll(packCacheDir, 0o755)
		if entries, err := os.ReadDir(packCacheDir); err == nil {
			for _, de := range entries {
				if strings.HasSuffix(de.Name(), ".pack") {
					st.knownPacks[strings.TrimSuffix(de.Name(), ".pack")] = struct{}{}
				}
			}
		}
	}
	return st
}

func (o *ObjectCASStore) Metrics() ObjectCASMetrics {
	return ObjectCASMetrics{
		S3Heads:     o.S3.S3Heads.Load(),
		S3Gets:      o.S3.S3Gets.Load(),
		S3Puts:      o.S3.S3Puts.Load(),
		CacheHits:   o.CacheHits.Load(),
		CacheMisses: o.CacheMisses.Load(),
		BytesUp:     o.S3.BytesUp.Load(),
		BytesDown:   o.S3.BytesDown.Load(),
	}
}

func (o *ObjectCASStore) isKnownPack(packID string) bool {
	o.mu.RLock()
	_, ok := o.knownPacks[packID]
	o.mu.RUnlock()
	return ok
}

func (o *ObjectCASStore) markKnownPack(packID string) {
	o.mu.Lock()
	o.knownPacks[packID] = struct{}{}
	o.mu.Unlock()
}

func (o *ObjectCASStore) Push(branch string) error {
	if err := cas.ValidateBranch(branch); err != nil {
		return err
	}
	commit, err := o.Local.ResolveRef(branch)
	if err != nil {
		return err
	}
	if cas.IsLazyRef(commit) {
		commit, err = o.Local.PromoteLazy(branch, nil)
		if err != nil {
			return err
		}
	}
	packEntries, err := os.ReadDir(filepath.Join(o.Local.Dir, "packs"))
	if err != nil {
		return err
	}
	var toUpload []string
	for _, de := range packEntries {
		if !strings.HasSuffix(de.Name(), ".pack") {
			continue
		}
		pid := strings.TrimSuffix(de.Name(), ".pack")
		if o.isKnownPack(pid) {
			o.CacheHits.Add(1)
			continue
		}
		toUpload = append(toUpload, de.Name())
	}

	if len(toUpload) > 0 {
		workers := o.UploadWorkers
		if workers < 1 {
			workers = 1
		}
		if workers > len(toUpload) {
			workers = len(toUpload)
		}
		ch := make(chan string, len(toUpload))
		for _, name := range toUpload {
			ch <- name
		}
		close(ch)
		var wg sync.WaitGroup
		var firstErr error
		var errOnce sync.Once
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for name := range ch {
					pid := strings.TrimSuffix(name, ".pack")
					key := "packs/" + name
					exists, err := o.S3.Head(key)
					if err != nil {
						errOnce.Do(func() { firstErr = err })
						return
					}
					if !exists {
						o.CacheMisses.Add(1)
						data, err := os.ReadFile(filepath.Join(o.Local.Dir, "packs", name))
						if err != nil {
							errOnce.Do(func() { firstErr = err })
							return
						}
						if err := o.S3.Put(key, data); err != nil {
							errOnce.Do(func() { firstErr = err })
							return
						}
						if o.PackCacheDir != "" {
							_ = os.WriteFile(filepath.Join(o.PackCacheDir, name), data, 0o444)
						}
					}
					o.markKnownPack(pid)
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
	}
	manData, err := os.ReadFile(filepath.Join(o.Local.Dir, "manifests", commit+".json"))
	if err != nil {
		return err
	}
	if err := o.S3.Put("manifests/"+commit+".json", manData); err != nil {
		return err
	}
	idxData, err := os.ReadFile(filepath.Join(o.Local.Dir, "index.json"))
	if err != nil {
		return err
	}
	if err := o.S3.Put("index.json", idxData); err != nil {
		return err
	}
	return o.S3.Put("refs/"+branch, []byte(commit))
}

// PullAndRestore downloads metadata + required packs (using PackCacheDir when
// available to eliminate redundant S3 GETs) and restores the tree to dest.
func (o *ObjectCASStore) PullAndRestore(branch, dest string) (*cas.RestoreReport, error) {
	return o.PullAndRestoreWithOptions(branch, cas.RestoreOptions{Out: dest})
}

func (o *ObjectCASStore) PullAndRestoreWithOptions(branch string, restoreOpts cas.RestoreOptions) (*cas.RestoreReport, error) {
	if err := cas.ValidateBranch(branch); err != nil {
		return nil, err
	}
	for _, sub := range []string{"packs", "manifests", "refs", "pins"} {
		if err := os.MkdirAll(filepath.Join(o.Local.Dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	refBytes, err := o.S3.Get("refs/" + branch)
	if err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(string(refBytes))
	if err := os.WriteFile(filepath.Join(o.Local.Dir, "refs", branch), []byte(commit), 0o644); err != nil {
		return nil, err
	}
	idxBytes, err := o.S3.Get("index.json")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(o.Local.Dir, "index.json"), idxBytes, 0o644); err != nil {
		return nil, err
	}
	manBytes, err := o.S3.Get("manifests/" + commit + ".json")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(o.Local.Dir, "manifests", commit+".json"), manBytes, 0o644); err != nil {
		return nil, err
	}

	idx, err := cas.DecodeIndex(idxBytes)
	if err != nil {
		return nil, err
	}
	neededPacks := make(map[string]struct{})
	for _, loc := range idx.Chunks {
		neededPacks[loc.PackID] = struct{}{}
	}
	for pid := range neededPacks {
		localPack := filepath.Join(o.Local.Dir, "packs", pid+".pack")
		if _, err := os.Stat(localPack); err == nil {
			o.CacheHits.Add(1)
			o.markKnownPack(pid)
			continue
		}
		if o.PackCacheDir != "" {
			cachedPack := filepath.Join(o.PackCacheDir, pid+".pack")
			if _, err := os.Stat(cachedPack); err == nil {
				o.CacheHits.Add(1)
				o.markKnownPack(pid)
				if err := os.Link(cachedPack, localPack); err != nil {
					data, rerr := os.ReadFile(cachedPack)
					if rerr != nil {
						return nil, rerr
					}
					if werr := os.WriteFile(localPack, data, 0o644); werr != nil {
						return nil, werr
					}
				}
				continue
			}
		}
		o.CacheMisses.Add(1)
		data, err := o.S3.Get("packs/" + pid + ".pack")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(localPack, data, 0o644); err != nil {
			return nil, err
		}
		if o.PackCacheDir != "" {
			_ = os.WriteFile(filepath.Join(o.PackCacheDir, pid+".pack"), data, 0o444)
		}
		o.markKnownPack(pid)
	}
	restoreOpts.Ref = commit
	return o.Local.RestoreWithOptions(restoreOpts)
}

// LocalHTTPServer is a tiny in-process HTTP object store for offline tests.
type LocalHTTPServer struct {
	Endpoint string
	srv      *http.Server
	ln       net.Listener
	mu       sync.RWMutex
	objects  map[string][]byte
}

func StartLocalHTTPServer() (*LocalHTTPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &LocalHTTPServer{
		Endpoint: "http://" + ln.Addr().String(),
		ln:       ln,
		objects:  make(map[string][]byte),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			s.mu.RLock()
			data, ok := s.objects[r.URL.Path]
			s.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			s.mu.Lock()
			s.objects[r.URL.Path] = data
			s.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			s.mu.RLock()
			data, ok := s.objects[r.URL.Path]
			s.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodDelete:
			s.mu.Lock()
			delete(s.objects, r.URL.Path)
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	s.srv = &http.Server{Handler: mux}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

func (s *LocalHTTPServer) Close() error {
	return s.srv.Close()
}
