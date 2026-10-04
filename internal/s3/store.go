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
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

const (
	objectSuffix = ".__obj__"
	metaSuffix   = ".__meta__"
)

var (
	errNoSuchBucket   = errors.New("NoSuchBucket")
	errInvalidBucket  = errors.New("InvalidBucketName")
	errOutsideRoot    = errors.New("path resolves outside the S3 data directory")
	errExists         = errors.New("PreconditionFailed")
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
			target := filepath.Join(filepath.Dir(path), encoded+suffix)
			// Both names on disk means both were written; renaming would
			// replace one with the other.
			if _, err := os.Lstat(target); err == nil {
				logx.Warnf("s3", "not renaming %s: %s already exists", path, target)
				continue
			}
			if err := os.Rename(path, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// Root is the directory buckets live in.
func (s *Store) Root() string { return s.root }

// ValidBucketName applies S3's general purpose bucket naming rules
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/bucketnamingrules.html).
// A name that passes is also a single safe path segment.
func ValidBucketName(name string) bool {
	if len(name) < 3 || len(name) > 63 || strings.Contains(name, "..") || net.ParseIP(name) != nil {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if !alnum && (c != '.' && c != '-' || i == 0 || i == len(name)-1) {
			return false
		}
	}
	for _, prefix := range []string{"xn--", "sthree-", "amzn-s3-demo-"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	for _, suffix := range []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3", "--table-s3"} {
		if strings.HasSuffix(name, suffix) {
			return false
		}
	}
	return true
}

// bucketDir is a bucket's directory, refusing a name S3 would refuse (which
// covers every name that is not one path segment under root).
func (s *Store) bucketDir(name string) (string, error) {
	if !ValidBucketName(name) {
		return "", errInvalidBucket
	}
	return s.inside(filepath.Join(s.root, name))
}

// inside returns path when it is below root. Names and keys are validated
// or escaped before they get here; this is the backstop.
func (s *Store) inside(path string) (string, error) {
	rel, err := filepath.Rel(s.root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errOutsideRoot
	}
	return path, nil
}

// CreateBucket makes a bucket (no error if it exists).
func (s *Store) CreateBucket(name string) error {
	dir, err := s.bucketDir(name)
	if err != nil {
		return err
	}
	return os.MkdirAll(dir, 0o755)
}

// BucketExists reports whether a bucket exists.
func (s *Store) BucketExists(name string) bool {
	dir, err := s.bucketDir(name)
	if err != nil {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// checkBucket is errInvalidBucket for a bad name, errNoSuchBucket for a
// missing bucket.
func (s *Store) checkBucket(name string) error {
	if !ValidBucketName(name) {
		return errInvalidBucket
	}
	if !s.BucketExists(name) {
		return errNoSuchBucket
	}
	return nil
}

// Buckets lists bucket names.
func (s *Store) Buckets() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && ValidBucketName(e.Name()) {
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
	dir, err := s.bucketDir(name)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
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

// paths are the files holding an object's bytes and its metadata. Each key
// segment is escaped, so "..", "/x" and `a\b` stay inside the bucket.
func (s *Store) paths(bucket, key string) (object, meta string, err error) {
	dir, err := s.bucketDir(bucket)
	if err != nil {
		return "", "", err
	}
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = encodeSegment(seg)
	}
	base, err := s.inside(filepath.Join(append([]string{dir}, segs...)...))
	if err != nil || !strings.HasPrefix(base, dir+string(filepath.Separator)) {
		return "", "", errOutsideRoot
	}
	return base + objectSuffix, base + metaSuffix, nil
}

// Put writes an object from r, returning its metadata.
func (s *Store) Put(bucket string, meta Meta, r io.Reader) (Meta, error) {
	return s.PutMD5(bucket, meta, r, nil)
}

// PutMD5 is Put that keeps nothing (errBadDigest) unless the body's MD5 is
// wantMD5, as S3 does for a Content-MD5 header; nil checks nothing.
func (s *Store) PutMD5(bucket string, meta Meta, r io.Reader, wantMD5 []byte) (Meta, error) {
	return s.put(bucket, meta, r, wantMD5, false)
}

// PutIfAbsent is PutMD5 for If-None-Match: *: errExists when the key
// exists, checked under the same lock as the write so two creators cannot
// both succeed.
func (s *Store) PutIfAbsent(bucket string, meta Meta, r io.Reader, wantMD5 []byte) (Meta, error) {
	return s.put(bucket, meta, r, wantMD5, true)
}

func (s *Store) put(bucket string, meta Meta, r io.Reader, wantMD5 []byte, ifAbsent bool) (Meta, error) {
	if err := s.checkBucket(bucket); err != nil {
		return Meta{}, err
	}
	path, metaPath, err := s.paths(bucket, meta.Key)
	if err != nil {
		return Meta{}, err
	}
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
	if ifAbsent {
		if _, err := os.Stat(path); err == nil {
			return Meta{}, errExists
		}
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return Meta{}, err
	}
	raw, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(metaPath, raw, 0o644); err != nil {
		return Meta{}, err
	}
	return meta, nil
}

// Head returns an object's metadata.
func (s *Store) Head(bucket, key string) (Meta, error) {
	if err := s.checkBucket(bucket); err != nil {
		return Meta{}, err
	}
	path, metaPath, err := s.paths(bucket, key)
	if err != nil {
		return Meta{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, err := os.Stat(path)
	if err != nil {
		return Meta{}, errNoSuchKey
	}
	return readMeta(metaPath, key, info), nil
}

// readMeta is an object's metadata, given its file's info; the caller holds
// the lock.
func readMeta(metaPath, key string, info os.FileInfo) Meta {
	var meta Meta
	raw, err := os.ReadFile(metaPath)
	if err == nil {
		_ = json.Unmarshal(raw, &meta)
	}
	// A file dropped into the directory by hand still reads as an object.
	if meta.Key == "" {
		meta = Meta{Key: key, LastModified: info.ModTime().UTC(), ETag: fmt.Sprintf(`"%x"`, md5.Sum([]byte(key+info.ModTime().String())))}
	}
	meta.Size = info.Size()
	return meta
}

// Open returns an object's metadata and an open file. Both are read under
// the lock, from the opened file, so a concurrent Put cannot leave the
// metadata describing other bytes than the file.
func (s *Store) Open(bucket, key string) (Meta, *os.File, error) {
	if err := s.checkBucket(bucket); err != nil {
		return Meta{}, nil, err
	}
	path, metaPath, err := s.paths(bucket, key)
	if err != nil {
		return Meta{}, nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, err := os.Open(path)
	if err != nil {
		return Meta{}, nil, errNoSuchKey
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		f.Close()
		return Meta{}, nil, errNoSuchKey
	}
	return readMeta(metaPath, key, info), f, nil
}

// Delete removes an object; deleting a missing key succeeds, as in S3.
func (s *Store) Delete(bucket, key string) (bool, error) {
	if err := s.checkBucket(bucket); err != nil {
		return false, err
	}
	path, metaPath, err := s.paths(bucket, key)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = os.Remove(path)
	_ = os.Remove(metaPath)
	if err == nil {
		s.pruneEmptyDirs(bucket, filepath.Dir(path))
	}
	return err == nil, nil
}

func (s *Store) pruneEmptyDirs(bucket, dir string) {
	bucketDir, err := s.bucketDir(bucket)
	if err != nil {
		return
	}
	for dir != bucketDir && strings.HasPrefix(dir, bucketDir+string(filepath.Separator)) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// Keys returns every key in a bucket in S3's (byte-wise) order.
func (s *Store) Keys(bucket string) ([]string, error) {
	if err := s.checkBucket(bucket); err != nil {
		return nil, err
	}
	base, err := s.bucketDir(bucket)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var keys []string
	err = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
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
	if err := s.checkBucket(bucket); err != nil {
		return err
	}
	if strings.ContainsAny(id, `/\.`) || id == "" {
		return errNoSuchUpload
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
func (s *Store) CompleteUpload(id string, parts []CompletedPart, wantSize int64, ifAbsent bool) (Meta, error) {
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
	meta, err = s.put(up.Bucket, meta, io.MultiReader(readers...), nil, ifAbsent)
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
