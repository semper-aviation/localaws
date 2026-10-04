// Package s3 is a file-backed S3 (path-style) with multipart uploads and
// EventBridge "Object Created"/"Object Deleted" notifications.
package s3

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	objectSuffix = ".__obj__"
	metaSuffix   = ".__meta__"
)

var (
	errNoSuchBucket   = errors.New("NoSuchBucket")
	errNoSuchKey      = errors.New("NoSuchKey")
	errNoSuchUpload   = errors.New("NoSuchUpload")
	errBadDigest      = errors.New("BadDigest")
	errInvalidPart    = errors.New("InvalidPart")
	errEntityTooSmall = errors.New("EntityTooSmall")
	errSizeMismatch   = errors.New("object size mismatch")
)

// minPartSize is the smallest part S3 accepts, except for the last one
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/qfacts.html).
const minPartSize = 5 << 20

// Meta is what S3 keeps about an object besides its bytes.
type Meta struct {
	Key                string            `json:"key"`
	Size               int64             `json:"size"`
	ETag               string            `json:"etag"`
	LastModified       time.Time         `json:"lastModified"`
	ContentType        string            `json:"contentType,omitempty"`
	ContentEncoding    string            `json:"contentEncoding,omitempty"`
	ContentDisposition string            `json:"contentDisposition,omitempty"`
	ContentLanguage    string            `json:"contentLanguage,omitempty"`
	CacheControl       string            `json:"cacheControl,omitempty"`
	Expires            string            `json:"expires,omitempty"`
	UserMetadata       map[string]string `json:"userMetadata,omitempty"`
	Tags               map[string]string `json:"tags,omitempty"`
}

// Store keeps buckets as directories under root. Each object is a readable
// file named <key>.__obj__ with its metadata beside it in <key>.__meta__.
type Store struct {
	root string
	mu   sync.RWMutex
}

// NewStore uses root (created if missing).
func NewStore(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	if err := migrateCase(root); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

// migrateCase renames files stored before uppercase letters were escaped.
func migrateCase(root string) error {
	var paths []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		depth := len(strings.Split(rel, string(filepath.Separator)))
		if d.IsDir() && d.Name() == ".uploads" {
			return filepath.SkipDir
		}
		if depth >= 2 { // below a bucket
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Deepest first, so renaming a directory doesn't move paths still to do.
	sort.Slice(paths, func(i, j int) bool {
		return strings.Count(paths[i], string(filepath.Separator)) > strings.Count(paths[j], string(filepath.Separator))
	})
	for _, path := range paths {
		name := filepath.Base(path)
		suffix := ""
		for _, sfx := range []string{objectSuffix, metaSuffix} {
			if strings.HasSuffix(name, sfx) {
				name, suffix = strings.TrimSuffix(name, sfx), sfx
			}
		}
		if encoded := encodeSegment(decodeSegment(name)); encoded != name {
			if err := os.Rename(path, filepath.Join(filepath.Dir(path), encoded+suffix)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Root is the directory buckets live in.
func (s *Store) Root() string { return s.root }

// CreateBucket makes a bucket (no error if it exists).
func (s *Store) CreateBucket(name string) error {
	return os.MkdirAll(filepath.Join(s.root, name), 0o755)
}

// BucketExists reports whether a bucket exists.
func (s *Store) BucketExists(name string) bool {
	info, err := os.Stat(filepath.Join(s.root, name))
	return err == nil && info.IsDir()
}

// Buckets lists bucket names.
func (s *Store) Buckets() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// DeleteBucket removes an empty bucket.
func (s *Store) DeleteBucket(name string) error {
	keys, err := s.Keys(name)
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		return errors.New("BucketNotEmpty")
	}
	return os.RemoveAll(filepath.Join(s.root, name))
}

func encodeSegment(seg string) string {
	switch seg {
	case "":
		return "%"
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	// S3 keys are case-sensitive and a default macOS disk is not, so
	// uppercase letters are escaped too: IMG.JPG and img.jpg are two files.
	escaped := url.PathEscape(seg)
	var b strings.Builder
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		switch {
		case c == '%' && i+2 < len(escaped):
			b.WriteString(escaped[i : i+3])
			i += 2
		case c >= 'A' && c <= 'Z':
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func decodeSegment(seg string) string {
	if seg == "%" {
		return ""
	}
	decoded, err := url.PathUnescape(seg)
	if err != nil {
		return seg
	}
	return decoded
}

func (s *Store) basePath(bucket, key string) string {
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = encodeSegment(seg)
	}
	return filepath.Join(append([]string{s.root, bucket}, segs...)...)
}

// ObjectPath is the file holding an object's bytes.
func (s *Store) ObjectPath(bucket, key string) string {
	return s.basePath(bucket, key) + objectSuffix
}

func (s *Store) metaPath(bucket, key string) string {
	return s.basePath(bucket, key) + metaSuffix
}

// Put writes an object from r, returning its metadata.
func (s *Store) Put(bucket string, meta Meta, r io.Reader) (Meta, error) {
	return s.PutMD5(bucket, meta, r, nil)
}

// PutMD5 is Put that keeps nothing (errBadDigest) unless the body's MD5 is
// wantMD5, as S3 does for a Content-MD5 header; nil checks nothing.
func (s *Store) PutMD5(bucket string, meta Meta, r io.Reader, wantMD5 []byte) (Meta, error) {
	if !s.BucketExists(bucket) {
		return Meta{}, errNoSuchBucket
	}
	path := s.ObjectPath(bucket, meta.Key)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Meta{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".upload-*")
	if err != nil {
		return Meta{}, err
	}
	defer os.Remove(tmp.Name())
	hash := md5.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), r)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Meta{}, err
	}
	if wantMD5 != nil && !bytes.Equal(hash.Sum(nil), wantMD5) {
		return Meta{}, errBadDigest
	}
	if meta.ETag == "" {
		meta.ETag = `"` + hex.EncodeToString(hash.Sum(nil)) + `"`
	}
	meta.Size = size
	meta.LastModified = time.Now().UTC().Truncate(time.Millisecond)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Rename(tmp.Name(), path); err != nil {
		return Meta{}, err
	}
	raw, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(s.metaPath(bucket, meta.Key), raw, 0o644); err != nil {
		return Meta{}, err
	}
	return meta, nil
}

// Head returns an object's metadata.
func (s *Store) Head(bucket, key string) (Meta, error) {
	if !s.BucketExists(bucket) {
		return Meta{}, errNoSuchBucket
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.headLocked(bucket, key)
}

func (s *Store) headLocked(bucket, key string) (Meta, error) {
	info, err := os.Stat(s.ObjectPath(bucket, key))
	if err != nil {
		return Meta{}, errNoSuchKey
	}
	var meta Meta
	raw, err := os.ReadFile(s.metaPath(bucket, key))
	if err == nil {
		_ = json.Unmarshal(raw, &meta)
	}
	// A file dropped into the directory by hand still reads as an object.
	if meta.Key == "" {
		meta = Meta{Key: key, LastModified: info.ModTime().UTC(), ETag: fmt.Sprintf(`"%x"`, md5.Sum([]byte(key+info.ModTime().String())))}
	}
	meta.Size = info.Size()
	return meta, nil
}

// Open returns an object's metadata and an open file.
func (s *Store) Open(bucket, key string) (Meta, *os.File, error) {
	meta, err := s.Head(bucket, key)
	if err != nil {
		return Meta{}, nil, err
	}
	f, err := os.Open(s.ObjectPath(bucket, key))
	if err != nil {
		return Meta{}, nil, errNoSuchKey
	}
	return meta, f, nil
}

// Delete removes an object; deleting a missing key succeeds, as in S3.
func (s *Store) Delete(bucket, key string) (bool, error) {
	if !s.BucketExists(bucket) {
		return false, errNoSuchBucket
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.ObjectPath(bucket, key))
	_ = os.Remove(s.metaPath(bucket, key))
	if err == nil {
		s.pruneEmptyDirs(bucket, filepath.Dir(s.ObjectPath(bucket, key)))
	}
	return err == nil, nil
}

func (s *Store) pruneEmptyDirs(bucket, dir string) {
	bucketDir := filepath.Join(s.root, bucket)
	for dir != bucketDir && strings.HasPrefix(dir, bucketDir) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// Keys returns every key in a bucket in S3's (byte-wise) order.
func (s *Store) Keys(bucket string) ([]string, error) {
	if !s.BucketExists(bucket) {
		return nil, errNoSuchBucket
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	base := filepath.Join(s.root, bucket)
	var keys []string
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, objectSuffix) {
			return nil
		}
		rel, _ := filepath.Rel(base, strings.TrimSuffix(path, objectSuffix))
		segs := strings.Split(filepath.ToSlash(rel), "/")
		for i, seg := range segs {
			segs[i] = decodeSegment(seg)
		}
		keys = append(keys, strings.Join(segs, "/"))
		return nil
	})
	sort.Strings(keys)
	return keys, err
}

// Upload is an in-progress multipart upload.
type Upload struct {
	ID     string `json:"id"`
	Bucket string `json:"bucket"`
	Meta   Meta   `json:"meta"`
}

func (s *Store) uploadDir(id string) string {
	return filepath.Join(s.root, ".uploads", id)
}

// CreateUpload starts a multipart upload.
func (s *Store) CreateUpload(id, bucket string, meta Meta) error {
	if !s.BucketExists(bucket) {
		return errNoSuchBucket
	}
	dir := s.uploadDir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, _ := json.Marshal(Upload{ID: id, Bucket: bucket, Meta: meta})
	return os.WriteFile(filepath.Join(dir, "upload.json"), raw, 0o644)
}

// GetUpload loads a multipart upload.
func (s *Store) GetUpload(id string) (Upload, error) {
	var up Upload
	if strings.ContainsAny(id, `/\.`) {
		return up, errNoSuchUpload
	}
	raw, err := os.ReadFile(filepath.Join(s.uploadDir(id), "upload.json"))
	if err != nil {
		return up, errNoSuchUpload
	}
	err = json.Unmarshal(raw, &up)
	return up, err
}

// PutPart stores one part and returns its quoted ETag. Like PutMD5, it keeps
// nothing unless the part's MD5 is wantMD5 (nil checks nothing).
func (s *Store) PutPart(id string, number int, r io.Reader, wantMD5 []byte) (string, error) {
	if _, err := s.GetUpload(id); err != nil {
		return "", err
	}
	path := filepath.Join(s.uploadDir(id), fmt.Sprintf("%05d.part", number))
	tmp, err := os.CreateTemp(s.uploadDir(id), ".part-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	hash := md5.New()
	_, err = io.Copy(io.MultiWriter(tmp, hash), r)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if wantMD5 != nil && !bytes.Equal(hash.Sum(nil), wantMD5) {
		return "", errBadDigest
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return `"` + hex.EncodeToString(hash.Sum(nil)) + `"`, nil
}

// CompletedPart is a part as CompleteMultipartUpload lists it.
type CompletedPart struct {
	Number int
	ETag   string
}

// CompleteUpload joins the listed parts into the object, refusing a part
// that was not uploaded or whose ETag differs (errInvalidPart), and a part
// other than the last under 5 MiB (errEntityTooSmall). wantSize, when not
// negative, is the size the caller expects (errSizeMismatch otherwise).
func (s *Store) CompleteUpload(id string, parts []CompletedPart, wantSize int64) (Meta, error) {
	up, err := s.GetUpload(id)
	if err != nil {
		return Meta{}, err
	}
	var readers []io.Reader
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	etags := md5.New()
	var total int64
	for i, p := range parts {
		path := filepath.Join(s.uploadDir(id), fmt.Sprintf("%05d.part", p.Number))
		f, err := os.Open(path)
		if err != nil {
			return Meta{}, errInvalidPart
		}
		files = append(files, f)
		part := md5.New()
		size, err := io.Copy(part, f)
		if err != nil {
			return Meta{}, err
		}
		if strings.Trim(p.ETag, `"`) != hex.EncodeToString(part.Sum(nil)) {
			return Meta{}, errInvalidPart
		}
		if size < minPartSize && i < len(parts)-1 {
			return Meta{}, errEntityTooSmall
		}
		total += size
		etags.Write(part.Sum(nil))
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return Meta{}, err
		}
		readers = append(readers, f)
	}
	if wantSize >= 0 && wantSize != total {
		return Meta{}, errSizeMismatch
	}
	meta := up.Meta
	meta.ETag = fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(etags.Sum(nil)), len(parts))
	meta, err = s.Put(up.Bucket, meta, io.MultiReader(readers...))
	if err != nil {
		return Meta{}, err
	}
	_ = os.RemoveAll(s.uploadDir(id))
	return meta, nil
}

// AbortUpload discards a multipart upload.
func (s *Store) AbortUpload(id string) error {
	if _, err := s.GetUpload(id); err != nil {
		return err
	}
	return os.RemoveAll(s.uploadDir(id))
}
