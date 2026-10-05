package s3

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/sqs"
)

// Notifier receives object events for buckets with EventBridge enabled.
type Notifier func(event map[string]any)

// API serves path-style S3 requests (http://127.0.0.1:4566/<bucket>/<key>).
// Signatures are not checked, so presigned URLs work as-is until they
// expire.
type API struct {
	Store       *Store
	Region      string
	Account     string
	EventBridge map[string]bool
	Notify      Notifier
	// Fallback maps a bucket to its public URL: a GET or HEAD of a key the
	// bucket lacks here is sent there (redirected for a browser, fetched for
	// server code). Writes never are.
	Fallback map[string]string
	// OnFallback is told about each read sent to a public URL.
	OnFallback func(r *http.Request, bucket, key, url string, fetched bool)
	// Client fetches fallbacks for server code (a 30-second client if nil).
	Client *http.Client
}

type serverSideKey struct{}

// MarkServerSide flags a request that server code sent (the intercept
// preload routed it here), so a fallback is fetched rather than redirected.
func MarkServerSide(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), serverSideKey{}, true))
}

// serverSide reports a request a browser did not send: one the preload
// routed here, or one an SDK signed. Neither follows a redirect to another
// host.
func serverSide(r *http.Request) bool {
	if marked, _ := r.Context().Value(serverSideKey{}).(bool); marked {
		return true
	}
	return strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256")
}

type s3Error struct {
	XMLName    xml.Name `xml:"Error"`
	Code       string   `xml:"Code"`
	Message    string   `xml:"Message"`
	Key        string   `xml:"Key,omitempty"`
	BucketName string   `xml:"BucketName,omitempty"`
	RequestID  string   `xml:"RequestId"`
	status     int
}

func newErr(status int, code, message string) *s3Error {
	return &s3Error{Code: code, Message: message, status: status}
}

// Messages from S3's error list
// (https://docs.aws.amazon.com/AmazonS3/latest/API/API_Error.html).
const (
	msgNoSuchBucket = "The specified bucket does not exist"
	msgNoSuchKey    = "The specified key does not exist."
	msgNoSuchUpload = "The specified multipart upload does not exist. The upload ID might be invalid, or the multipart upload might have been aborted or completed."
	msgMalformedXML = "The XML you provided was not well-formed or did not validate against our published schema"
	msgPrecondition = "At least one of the preconditions you specified did not hold"
	msgInvalidName  = "The specified bucket is not valid."
)

// Sub-resources localaws does not implement. Left unchecked, a PUT or
// DELETE naming one would overwrite or delete the object or bucket itself.
var (
	objectSubresources = []string{"acl", "tagging", "retention", "legal-hold", "torrent", "restore", "attributes", "select"}
	bucketSubresources = []string{"versioning", "versions", "acl", "cors", "policy", "lifecycle", "tagging", "uploads", "notification",
		"encryption", "website", "logging", "replication", "ownershipControls", "publicAccessBlock", "accelerate",
		"requestPayment", "object-lock", "intelligent-tiering", "inventory", "metrics", "analytics"}
)

func subresource(query url.Values, names []string) string {
	for _, name := range names {
		if _, ok := query[name]; ok {
			return name
		}
	}
	return ""
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("x-amz-request-id", sqs.NewID())
	// Objects share an origin with the dashboard and the internal API, so a
	// stored HTML or SVG file must not be sniffed or run script there.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	if a.cors(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	rawBucket, rawKey, hasKey := strings.Cut(rest, "/")
	bucket, _ := url.PathUnescape(rawBucket)
	key, _ := url.PathUnescape(rawKey)
	query := r.URL.Query()

	var err *s3Error
	switch {
	case bucket != "" && !ValidBucketName(bucket):
		err = newErr(http.StatusBadRequest, "InvalidBucketName", msgInvalidName)
	case presignExpired(query, time.Now()):
		// S3 checks a presigned URL's expiry when the request arrives.
		err = newErr(http.StatusForbidden, "AccessDenied", "Request has expired")
	case bucket == "":
		err = a.listBuckets(w, r)
	case !hasKey || key == "":
		err = a.bucketOp(w, r, bucket, query)
	default:
		err = a.objectOp(w, r, bucket, key, query)
	}
	if err != nil {
		if err.Key == "" && hasKey {
			err.Key = key
		}
		if err.BucketName == "" {
			err.BucketName = bucket
		}
		err.RequestID = w.Header().Get("x-amz-request-id")
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(err.status)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(xml.Header))
			_ = xml.NewEncoder(w).Encode(err)
		}
	}
}

// cors lets a local web app (a page on localhost:3000, say) read objects
// with fetch and upload with presigned URLs; the server refuses any other
// origin before a request gets here. It answers a preflight itself.
func (a *API) cors(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	h.Add("Vary", "Origin")
	h.Set("Access-Control-Expose-Headers", "ETag, Content-Length, Content-Range, Content-Type, Last-Modified, x-amz-request-id, x-amz-version-id")
	if r.Method != http.MethodOptions || r.Header.Get("Access-Control-Request-Method") == "" {
		return false
	}
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, PUT, POST, DELETE")
	if requested := r.Header.Get("Access-Control-Request-Headers"); requested != "" {
		h.Set("Access-Control-Allow-Headers", requested)
	}
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusOK)
	return true
}

func (a *API) listBuckets(w http.ResponseWriter, r *http.Request) *s3Error {
	if r.Method != http.MethodGet {
		return newErr(http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	names, err := a.Store.Buckets()
	if err != nil {
		return internal(err)
	}
	type bucket struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	}
	var out struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		Xmlns   string   `xml:"xmlns,attr"`
		Owner   struct {
			ID string `xml:"ID"`
		} `xml:"Owner"`
		Buckets []bucket `xml:"Buckets>Bucket"`
	}
	out.Xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"
	out.Owner.ID = a.Account
	for _, name := range names {
		out.Buckets = append(out.Buckets, bucket{Name: name, CreationDate: time.Now().UTC().Format(time.RFC3339)})
	}
	return writeXML(w, out)
}

func (a *API) bucketOp(w http.ResponseWriter, r *http.Request, bucket string, query url.Values) *s3Error {
	if sub := subresource(query, bucketSubresources); sub != "" {
		return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement bucket "+sub)
	}
	switch r.Method {
	case http.MethodPut:
		if err := a.Store.CreateBucket(bucket); err != nil {
			return internal(err)
		}
		w.Header().Set("Location", "/"+bucket)
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodHead:
		if !a.Store.BucketExists(bucket) {
			return newErr(http.StatusNotFound, "NoSuchBucket", msgNoSuchBucket)
		}
		w.Header().Set("x-amz-bucket-region", a.Region)
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodDelete:
		if err := a.Store.DeleteBucket(bucket); err != nil {
			if errors.Is(err, errNoSuchBucket) {
				return newErr(http.StatusNotFound, "NoSuchBucket", msgNoSuchBucket)
			}
			return newErr(http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty")
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	case http.MethodPost:
		if _, ok := query["delete"]; ok {
			return a.deleteObjects(w, r, bucket)
		}
	case http.MethodGet:
		if !a.Store.BucketExists(bucket) {
			return newErr(http.StatusNotFound, "NoSuchBucket", msgNoSuchBucket)
		}
		if _, ok := query["location"]; ok {
			var out struct {
				XMLName xml.Name `xml:"LocationConstraint"`
				Xmlns   string   `xml:"xmlns,attr"`
				Value   string   `xml:",chardata"`
			}
			out.Xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"
			out.Value = a.Region
			return writeXML(w, out)
		}
		return a.listObjects(w, bucket, query)
	}
	return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement this bucket operation")
}

type owner struct {
	ID string `xml:"ID"`
}

type listEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
	Owner        *owner `xml:"Owner,omitempty"`
}

type commonPrefix struct {
	Prefix string `xml:"Prefix"`
}

func (a *API) listObjects(w http.ResponseWriter, bucket string, query url.Values) *s3Error {
	v2 := query.Get("list-type") == "2"
	prefix := query.Get("prefix")
	delimiter := query.Get("delimiter")
	encode := query.Get("encoding-type") == "url"
	maxKeys := 1000
	if s := query.Get("max-keys"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return newErr(http.StatusBadRequest, "InvalidArgument", "max-keys must be a non-negative integer")
		}
		maxKeys = min(n, 1000)
	}
	after := query.Get("marker")
	if v2 {
		after = query.Get("start-after")
		if token := query.Get("continuation-token"); token != "" {
			decoded, err := base64.StdEncoding.DecodeString(token)
			if err != nil {
				return newErr(http.StatusBadRequest, "InvalidArgument", "The continuation token provided is incorrect")
			}
			after = string(decoded)
		}
	}

	keys, err := a.Store.Keys(bucket)
	if err != nil {
		return internal(err)
	}
	// ListObjects returns each object's owner; ListObjectsV2 only with fetch-owner.
	var objectOwner *owner
	if !v2 || query.Get("fetch-owner") == "true" {
		objectOwner = &owner{ID: a.Account}
	}
	var contents []listEntry
	var prefixes []commonPrefix
	seenPrefix := map[string]bool{}
	truncated := false
	last := ""
	for _, key := range keys {
		if !strings.HasPrefix(key, prefix) || key <= after {
			continue
		}
		var p string
		if delimiter != "" {
			if i := strings.Index(key[len(prefix):], delimiter); i >= 0 {
				p = key[:len(prefix)+i+len(delimiter)]
			}
		}
		// S3 leaves out a common prefix that is not after the marker or
		// start-after, which also skips one the previous page returned.
		if p != "" && (p <= after || seenPrefix[p]) {
			continue
		}
		if len(contents)+len(prefixes) >= maxKeys {
			// max-keys=0 asks for no keys, not for a page that never ends.
			truncated = maxKeys > 0
			break
		}
		if p != "" {
			seenPrefix[p] = true
			prefixes = append(prefixes, commonPrefix{Prefix: maybeEncode(p, encode)})
			last = p
			continue
		}
		meta, err := a.Store.Head(bucket, key)
		if err != nil {
			continue
		}
		contents = append(contents, listEntry{
			Key:          maybeEncode(key, encode),
			LastModified: meta.LastModified.UTC().Format("2006-01-02T15:04:05.000Z"),
			ETag:         meta.ETag,
			Size:         meta.Size,
			StorageClass: "STANDARD",
			Owner:        objectOwner,
		})
		last = key
	}

	type result struct {
		XMLName               xml.Name       `xml:"ListBucketResult"`
		Xmlns                 string         `xml:"xmlns,attr"`
		Name                  string         `xml:"Name"`
		Prefix                string         `xml:"Prefix"`
		Marker                *string        `xml:"Marker,omitempty"`
		NextMarker            string         `xml:"NextMarker,omitempty"`
		ContinuationToken     string         `xml:"ContinuationToken,omitempty"`
		NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
		StartAfter            string         `xml:"StartAfter,omitempty"`
		KeyCount              *int           `xml:"KeyCount,omitempty"`
		MaxKeys               int            `xml:"MaxKeys"`
		Delimiter             string         `xml:"Delimiter,omitempty"`
		EncodingType          string         `xml:"EncodingType,omitempty"`
		IsTruncated           bool           `xml:"IsTruncated"`
		Contents              []listEntry    `xml:"Contents"`
		CommonPrefixes        []commonPrefix `xml:"CommonPrefixes"`
	}
	out := result{
		Xmlns:          "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:           bucket,
		Prefix:         maybeEncode(prefix, encode),
		MaxKeys:        maxKeys,
		Delimiter:      maybeEncode(delimiter, encode),
		IsTruncated:    truncated,
		Contents:       contents,
		CommonPrefixes: prefixes,
	}
	if encode {
		out.EncodingType = "url"
	}
	if v2 {
		count := len(contents) + len(prefixes)
		out.KeyCount = &count
		out.ContinuationToken = query.Get("continuation-token")
		out.StartAfter = maybeEncode(query.Get("start-after"), encode)
		if truncated {
			out.NextContinuationToken = base64.StdEncoding.EncodeToString([]byte(last))
		}
	} else {
		marker := query.Get("marker")
		out.Marker = &marker
		if truncated && delimiter != "" {
			out.NextMarker = maybeEncode(last, encode)
		}
	}
	return writeXML(w, out)
}

func (a *API) deleteObjects(w http.ResponseWriter, r *http.Request, bucket string) *s3Error {
	var req struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	body, _ := io.ReadAll(decodedBody(r))
	// A request deletes 1 to 1,000 keys
	// (https://docs.aws.amazon.com/AmazonS3/latest/API/API_DeleteObjects.html).
	if err := xml.Unmarshal(body, &req); err != nil || len(req.Objects) == 0 || len(req.Objects) > 1000 {
		return newErr(http.StatusBadRequest, "MalformedXML", msgMalformedXML)
	}
	type deleted struct {
		Key string `xml:"Key"`
	}
	var out struct {
		XMLName xml.Name  `xml:"DeleteResult"`
		Xmlns   string    `xml:"xmlns,attr"`
		Deleted []deleted `xml:"Deleted"`
	}
	out.Xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"
	for _, obj := range req.Objects {
		existed, err := a.Store.Delete(bucket, obj.Key)
		if err != nil {
			return newErr(http.StatusNotFound, "NoSuchBucket", msgNoSuchBucket)
		}
		if existed {
			a.notify("Object Deleted", "DeleteObject", bucket, Meta{Key: obj.Key})
		}
		if !req.Quiet {
			out.Deleted = append(out.Deleted, deleted{Key: obj.Key})
		}
	}
	return writeXML(w, out)
}

func (a *API) objectOp(w http.ResponseWriter, r *http.Request, bucket, key string, query url.Values) *s3Error {
	if sub := subresource(query, objectSubresources); sub != "" {
		return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement object "+sub)
	}
	uploadID := query.Get("uploadId")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if uploadID != "" {
			return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement ListParts")
		}
		return a.getObject(w, r, bucket, key, query)
	case http.MethodPut:
		wantMD5, derr := contentMD5(r.Header)
		if derr != nil {
			return derr
		}
		if uploadID != "" {
			number, err := strconv.Atoi(query.Get("partNumber"))
			if err != nil || number < 1 || number > 10000 {
				return newErr(http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive")
			}
			etag, perr := a.Store.PutPart(uploadID, number, decodedBody(r), wantMD5)
			switch {
			case errors.Is(perr, errBadDigest):
				return newErr(http.StatusBadRequest, "BadDigest", "The Content-MD5 you specified did not match what we received.")
			case perr != nil:
				return newErr(http.StatusNotFound, "NoSuchUpload", msgNoSuchUpload)
			}
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			return nil
		}
		if err := checkKey(key); err != nil {
			return err
		}
		a.ensureBucket(bucket)
		if source := r.Header.Get("x-amz-copy-source"); source != "" {
			return a.copyObject(w, r, bucket, key, source)
		}
		meta, merr := metaFromRequest(key, r.Header)
		if merr != nil {
			return merr
		}
		put := a.Store.PutMD5
		if ifNoneMatchAny(r) {
			put = a.Store.PutIfAbsent
		}
		meta, err := put(bucket, meta, decodedBody(r), wantMD5)
		switch {
		case errors.Is(err, errExists):
			return newErr(http.StatusPreconditionFailed, "PreconditionFailed", msgPrecondition)
		case errors.Is(err, errBadDigest):
			return newErr(http.StatusBadRequest, "BadDigest", "The Content-MD5 you specified did not match what we received.")
		case err != nil:
			return internal(err)
		}
		w.Header().Set("ETag", meta.ETag)
		w.WriteHeader(http.StatusOK)
		a.notify("Object Created", "PutObject", bucket, meta)
		return nil
	case http.MethodPost:
		if _, ok := query["uploads"]; ok {
			if err := checkKey(key); err != nil {
				return err
			}
			meta, merr := metaFromRequest(key, r.Header)
			if merr != nil {
				return merr
			}
			a.ensureBucket(bucket)
			id := strings.ReplaceAll(sqs.NewID(), "-", "")
			if err := a.Store.CreateUpload(id, bucket, meta); err != nil {
				return internal(err)
			}
			var out struct {
				XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
				Xmlns    string   `xml:"xmlns,attr"`
				Bucket   string   `xml:"Bucket"`
				Key      string   `xml:"Key"`
				UploadID string   `xml:"UploadId"`
			}
			out.Xmlns, out.Bucket, out.Key, out.UploadID = "http://s3.amazonaws.com/doc/2006-03-01/", bucket, key, id
			return writeXML(w, out)
		}
		if uploadID != "" {
			return a.completeUpload(w, r, bucket, key, uploadID)
		}
	case http.MethodDelete:
		if uploadID != "" {
			if err := a.Store.AbortUpload(uploadID); err != nil {
				return newErr(http.StatusNotFound, "NoSuchUpload", msgNoSuchUpload)
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		existed, err := a.Store.Delete(bucket, key)
		if err != nil {
			return newErr(http.StatusNotFound, "NoSuchBucket", msgNoSuchBucket)
		}
		if existed {
			a.notify("Object Deleted", "DeleteObject", bucket, Meta{Key: key})
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement this object operation")
}

// ifNoneMatchAny reports a write that must only create the key
// (If-None-Match: *); the store checks it under the lock that writes.
func ifNoneMatchAny(r *http.Request) bool {
	return r.Header.Get("If-None-Match") == "*"
}

func (a *API) getObject(w http.ResponseWriter, r *http.Request, bucket, key string, query url.Values) *s3Error {
	meta, file, err := a.Store.Open(bucket, key)
	if err != nil {
		if public, ok := a.Fallback[bucket]; ok {
			if a.fallback(w, r, bucket, key, public) {
				return nil
			}
		}
		if errors.Is(err, errNoSuchBucket) {
			return newErr(http.StatusNotFound, "NoSuchBucket", msgNoSuchBucket)
		}
		return newErr(http.StatusNotFound, "NoSuchKey", msgNoSuchKey)
	}
	defer file.Close()

	h := w.Header()
	h.Set("ETag", meta.ETag)
	h.Set("Last-Modified", meta.LastModified.UTC().Format(http.TimeFormat))
	switch preconditions(r.Header, meta) {
	case http.StatusPreconditionFailed:
		return newErr(http.StatusPreconditionFailed, "PreconditionFailed", msgPrecondition)
	case http.StatusNotModified:
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	start, end := int64(0), meta.Size-1
	status := http.StatusOK
	// An empty object has no byte a range could name: S3 answers 416.
	if rng := r.Header.Get("Range"); rng != "" {
		s, e, ok := parseRange(rng, meta.Size)
		if !ok {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", meta.Size))
			return newErr(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range cannot be satisfied.")
		}
		start, end, status = s, e, http.StatusPartialContent
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, meta.Size))
	}

	h.Set("Accept-Ranges", "bytes")
	contentType := meta.ContentType
	if contentType == "" {
		contentType = "binary/octet-stream"
	}
	h.Set("Content-Type", contentType)
	setIf(h, "Content-Encoding", meta.ContentEncoding)
	setIf(h, "Content-Disposition", meta.ContentDisposition)
	setIf(h, "Content-Language", meta.ContentLanguage)
	setIf(h, "Cache-Control", meta.CacheControl)
	setIf(h, "Expires", meta.Expires)
	for k, v := range meta.UserMetadata {
		h.Set("x-amz-meta-"+k, v)
	}
	if len(meta.Tags) > 0 {
		h.Set("x-amz-tagging-count", strconv.Itoa(len(meta.Tags)))
	}
	// Presigned GETs may override response headers; S3 applies them only to
	// a successful response.
	for param, header := range map[string]string{
		"response-content-type":        "Content-Type",
		"response-content-disposition": "Content-Disposition",
		"response-content-encoding":    "Content-Encoding",
		"response-content-language":    "Content-Language",
		"response-cache-control":       "Cache-Control",
		"response-expires":             "Expires",
	} {
		if v := query.Get(param); v != "" {
			h.Set(header, v)
		}
	}
	length := end - start + 1
	if meta.Size == 0 {
		length = 0
	}
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(status)
	if r.Method == http.MethodHead || length == 0 {
		return nil
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	_, _ = io.CopyN(w, file, length)
	return nil
}

// fallbackHeaders are what a fetched fallback passes on.
var fallbackHeaders = []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Content-Encoding", "Content-Disposition", "Cache-Control", "ETag", "Last-Modified", "Expires"}

// fallback sends a read of a missing key to the bucket's public URL: a
// redirect for a browser, the object itself for server code. It reports
// false when it could not, and the read fails as a missing key.
func (a *API) fallback(w http.ResponseWriter, r *http.Request, bucket, key, public string) bool {
	segments := strings.Split(key, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	target := strings.TrimSuffix(public, "/") + "/" + strings.Join(segments, "/")
	if !serverSide(r) {
		if a.OnFallback != nil {
			a.OnFallback(r, bucket, key, target, false)
		}
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusFound)
		return true
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
	if err != nil {
		return false
	}
	for _, h := range []string{"Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		logx.Warnf("s3", "fetching %s for %s/%s: %v", target, bucket, key, err)
		return false
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusForbidden {
		// A public bucket answers 403 for a key it lacks too.
		return false
	}
	if a.OnFallback != nil {
		a.OnFallback(r, bucket, key, target, true)
	}
	for _, h := range fallbackHeaders {
		if v := res.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, res.Body)
	}
	return true
}

// preconditions evaluates the conditional headers in RFC 7232's order,
// which gives the precedence S3 documents: If-Match decides over
// If-Unmodified-Since, If-None-Match over If-Modified-Since. It returns 0
// when the request should proceed.
func preconditions(h http.Header, meta Meta) int {
	modified := meta.LastModified.Truncate(time.Second) // Last-Modified has second precision
	if v := h.Get("If-Match"); v != "" {
		if !etagMatches(v, meta.ETag) {
			return http.StatusPreconditionFailed
		}
	} else if t, err := http.ParseTime(h.Get("If-Unmodified-Since")); err == nil && modified.After(t) {
		return http.StatusPreconditionFailed
	}
	if v := h.Get("If-None-Match"); v != "" {
		if etagMatches(v, meta.ETag) {
			return http.StatusNotModified
		}
	} else if t, err := http.ParseTime(h.Get("If-Modified-Since")); err == nil && !modified.After(t) {
		return http.StatusNotModified
	}
	return 0
}

// etagMatches reports whether a conditional header's list of entity tags
// (or *) names etag.
func etagMatches(header, etag string) bool {
	for _, tag := range strings.Split(header, ",") {
		tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/")
		if tag == "*" || strings.Trim(tag, `"`) == strings.Trim(etag, `"`) {
			return true
		}
	}
	return false
}

func (a *API) copyObject(w http.ResponseWriter, r *http.Request, bucket, key, source string) *s3Error {
	source, uerr := url.PathUnescape(strings.TrimPrefix(strings.SplitN(source, "?", 2)[0], "/"))
	srcBucket, srcKey, ok := strings.Cut(source, "/")
	if uerr != nil || !ok || srcKey == "" {
		return newErr(http.StatusBadRequest, "InvalidArgument", "Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
	}
	if !ValidBucketName(srcBucket) {
		return newErr(http.StatusBadRequest, "InvalidBucketName", msgInvalidName)
	}
	srcMeta, file, err := a.Store.Open(srcBucket, srcKey)
	if err != nil {
		if errors.Is(err, errNoSuchBucket) {
			return newErr(http.StatusNotFound, "NoSuchBucket", msgNoSuchBucket)
		}
		return newErr(http.StatusNotFound, "NoSuchKey", msgNoSuchKey)
	}
	defer file.Close()
	meta := srcMeta
	meta.Key = key
	meta.ETag = ""
	if strings.EqualFold(r.Header.Get("x-amz-metadata-directive"), "REPLACE") {
		replaced, merr := metaFromRequest(key, r.Header)
		if merr != nil {
			return merr
		}
		meta, meta.Tags = replaced, srcMeta.Tags
	}
	// Tags are copied unless x-amz-tagging-directive says REPLACE.
	if strings.EqualFold(r.Header.Get("x-amz-tagging-directive"), "REPLACE") {
		tags, terr := parseTagging(r.Header.Get("x-amz-tagging"))
		if terr != nil {
			return terr
		}
		meta.Tags = tags
	}
	meta, perr := a.Store.Put(bucket, meta, file)
	if perr != nil {
		return internal(perr)
	}
	var out struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		LastModified string   `xml:"LastModified"`
		ETag         string   `xml:"ETag"`
	}
	out.LastModified = meta.LastModified.Format("2006-01-02T15:04:05.000Z")
	out.ETag = meta.ETag
	a.notify("Object Created", "CopyObject", bucket, meta)
	return writeXML(w, out)
}

func (a *API) completeUpload(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) *s3Error {
	var req struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	body, _ := io.ReadAll(decodedBody(r))
	if err := xml.Unmarshal(body, &req); err != nil || len(req.Parts) == 0 {
		return newErr(http.StatusBadRequest, "MalformedXML", msgMalformedXML)
	}
	parts := make([]CompletedPart, 0, len(req.Parts))
	for i, p := range req.Parts {
		if i > 0 && p.PartNumber <= req.Parts[i-1].PartNumber {
			return newErr(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order. Parts list must be specified in order by part number.")
		}
		parts = append(parts, CompletedPart{Number: p.PartNumber, ETag: p.ETag})
	}
	wantSize := int64(-1)
	if v := r.Header.Get("x-amz-mp-object-size"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return newErr(http.StatusBadRequest, "InvalidArgument", "x-amz-mp-object-size must be a non-negative integer")
		}
		wantSize = n
	}
	meta, err := a.Store.CompleteUpload(uploadID, parts, wantSize, ifNoneMatchAny(r))
	switch {
	case errors.Is(err, errExists):
		return newErr(http.StatusPreconditionFailed, "PreconditionFailed", msgPrecondition)
	case errors.Is(err, errInvalidPart):
		return newErr(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found. The part might not have been uploaded, or the specified entity tag might not have matched the part's entity tag.")
	case errors.Is(err, errEntityTooSmall):
		return newErr(http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size.")
	case errors.Is(err, errSizeMismatch):
		return newErr(http.StatusBadRequest, "InvalidRequest", "The object size does not match x-amz-mp-object-size")
	case errors.Is(err, errNoSuchUpload):
		return newErr(http.StatusNotFound, "NoSuchUpload", msgNoSuchUpload)
	case err != nil:
		return internal(err)
	}
	var out struct {
		XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Location string   `xml:"Location"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		ETag     string   `xml:"ETag"`
	}
	out.Xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"
	out.Location = "http://" + r.Host + "/" + bucket + "/" + key
	out.Bucket, out.Key, out.ETag = bucket, key, meta.ETag
	a.notify("Object Created", "CompleteMultipartUpload", bucket, meta)
	return writeXML(w, out)
}

// ensureBucket creates a bucket on first write. Buckets come from env vars
// (PUBLIC_IMAGE_BUCKET_NAME and friends) that no stack declares.
func (a *API) ensureBucket(bucket string) {
	if a.Store.BucketExists(bucket) {
		return
	}
	logx.Warnf("s3", "write to unknown bucket %s: creating it", bucket)
	_ = a.Store.CreateBucket(bucket)
}

func (a *API) notify(detailType, reason, bucket string, meta Meta) {
	if a.Notify == nil || !a.EventBridge[bucket] {
		return
	}
	object := map[string]any{"key": eventKey(meta.Key), "sequencer": strconv.FormatInt(time.Now().UnixNano(), 16)}
	detail := map[string]any{
		"version":           "0",
		"event-version":     "1.2",
		"bucket":            map[string]any{"name": bucket},
		"object":            object,
		"request-id":        sqs.NewID(),
		"requester":         a.Account,
		"source-ip-address": "127.0.0.1",
		"reason":            reason,
	}
	// The fields S3 documents for each event
	// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/ev-events.html).
	switch detailType {
	case "Object Created":
		object["size"] = meta.Size
		object["etag"] = strings.Trim(meta.ETag, `"`)
		if reason == "CopyObject" {
			object["has-object-annotation"] = false
		}
	case "Object Deleted":
		detail["deletion-type"] = "Permanently Deleted" // buckets are unversioned
	}
	a.Notify(map[string]any{
		"version":     "0",
		"id":          sqs.NewID(),
		"detail-type": detailType,
		"source":      "aws.s3",
		"account":     a.Account,
		"time":        time.Now().UTC().Format(time.RFC3339),
		"region":      a.Region,
		"resources":   []any{"arn:aws:s3:::" + bucket},
		"detail":      detail,
	})
}

// eventKey encodes a key the way S3 event notifications do (form-encoded,
// '/' kept), so consumers undo it with decodeURIComponent.
func eventKey(key string) string {
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.QueryEscape(seg)
	}
	return strings.Join(segs, "/")
}

// metaFromRequest reads an upload's metadata and tags, refusing what S3
// refuses: user metadata over 2 KB
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/UsingMetadata.html)
// and an invalid tag set.
func metaFromRequest(key string, h http.Header) (Meta, *s3Error) {
	meta := metaFromHeaders(key, h)
	size := 0
	for k, v := range meta.UserMetadata {
		size += len(k) + len(v)
	}
	if size > 2048 {
		return Meta{}, newErr(http.StatusBadRequest, "MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size.")
	}
	tags, err := parseTagging(h.Get("x-amz-tagging"))
	if err != nil {
		return Meta{}, err
	}
	meta.Tags = tags
	return meta, nil
}

// parseTagging reads an x-amz-tagging header (URL query parameters) and
// applies S3's tag limits: at most 10 tags with unique keys, a key of 1 to
// 128 and a value of up to 256 UTF-16 code units
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-tagging.html).
func parseTagging(header string) (map[string]string, *s3Error) {
	if header == "" {
		return nil, nil
	}
	invalid := func(message string) *s3Error {
		return newErr(http.StatusBadRequest, "InvalidTag", message)
	}
	values, err := url.ParseQuery(header)
	if err != nil {
		return nil, invalid("The tag set must be encoded as URL query parameters")
	}
	if len(values) > 10 {
		return nil, invalid("Object tags cannot be greater than 10")
	}
	tags := map[string]string{}
	for k, vs := range values {
		if len(vs) > 1 {
			return nil, invalid("Cannot provide multiple Tags with the same key")
		}
		if n := len(utf16.Encode([]rune(k))); n < 1 || n > 128 {
			return nil, invalid("The TagKey you have provided is invalid")
		}
		if len(utf16.Encode([]rune(vs[0]))) > 256 {
			return nil, invalid("The TagValue you have provided is invalid")
		}
		tags[k] = vs[0]
	}
	return tags, nil
}

// checkKey refuses a key over 1,024 bytes
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-keys.html).
func checkKey(key string) *s3Error {
	if len(key) > 1024 {
		return newErr(http.StatusBadRequest, "KeyTooLongError", "Your key is too long.")
	}
	return nil
}

// contentMD5 decodes a Content-MD5 header; nil when there is none.
func contentMD5(h http.Header) ([]byte, *s3Error) {
	v := h.Get("Content-MD5")
	if v == "" {
		return nil, nil
	}
	sum, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(sum) != md5.Size {
		return nil, newErr(http.StatusBadRequest, "InvalidDigest", "The Content-MD5 you specified is not valid.")
	}
	return sum, nil
}

// presignExpired reports whether a SigV4 presigned URL is past
// X-Amz-Date + X-Amz-Expires.
func presignExpired(query url.Values, now time.Time) bool {
	signed, err := time.Parse("20060102T150405Z", query.Get("X-Amz-Date"))
	if err != nil {
		return false
	}
	seconds, err := strconv.Atoi(query.Get("X-Amz-Expires"))
	if err != nil {
		return false
	}
	return now.After(signed.Add(time.Duration(seconds) * time.Second))
}

func metaFromHeaders(key string, h http.Header) Meta {
	meta := Meta{
		Key:                key,
		ContentType:        h.Get("Content-Type"),
		ContentEncoding:    stripAWSChunked(h.Get("Content-Encoding")),
		ContentDisposition: h.Get("Content-Disposition"),
		ContentLanguage:    h.Get("Content-Language"),
		CacheControl:       h.Get("Cache-Control"),
		Expires:            h.Get("Expires"),
	}
	for name, values := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-meta-") && len(values) > 0 {
			if meta.UserMetadata == nil {
				meta.UserMetadata = map[string]string{}
			}
			meta.UserMetadata[strings.TrimPrefix(lower, "x-amz-meta-")] = values[0]
		}
	}
	return meta
}

func stripAWSChunked(encoding string) string {
	var kept []string
	for _, part := range strings.Split(encoding, ",") {
		part = strings.TrimSpace(part)
		if part != "" && part != "aws-chunked" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, ",")
}

// decodedBody undoes aws-chunked encoding, which recent SDKs use for
// uploads with a trailing checksum (STREAMING-UNSIGNED-PAYLOAD-TRAILER).
func decodedBody(r *http.Request) io.Reader {
	sha := r.Header.Get("x-amz-content-sha256")
	if strings.HasPrefix(sha, "STREAMING-") || strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
		return &chunkedReader{r: bufio.NewReader(r.Body)}
	}
	return r.Body
}

const maxChunkSize = 5 << 30

type chunkedReader struct {
	r         *bufio.Reader
	remaining int64
	done      bool
	err       error
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	for c.remaining == 0 {
		if c.done {
			return 0, io.EOF
		}
		if c.err != nil {
			return 0, c.err
		}
		line, err := c.r.ReadString('\n')
		if err != nil {
			c.err = err
			return 0, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue // the CRLF after a chunk's data
		}
		sizeHex, _, _ := strings.Cut(line, ";")
		size, err := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
		// A chunk bigger than S3's 5 GiB object limit is a corrupt size line.
		if err != nil || size < 0 || size > maxChunkSize {
			c.err = fmt.Errorf("bad aws-chunked size line %q", line)
			return 0, c.err
		}
		if size == 0 {
			c.done = true // trailers (checksums, signature) follow; not verified
			_, _ = io.Copy(io.Discard, c.r)
			return 0, io.EOF
		}
		c.remaining = size
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	if err == io.EOF && c.remaining > 0 {
		err = io.ErrUnexpectedEOF
	}
	if err == io.EOF {
		err = nil
	}
	return n, err
}

func maybeEncode(s string, encode bool) string {
	if !encode {
		return s
	}
	return strings.ReplaceAll(url.QueryEscape(s), "%2F", "/")
}

func parseRange(header string, size int64) (int64, int64, bool) {
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok || strings.Contains(spec, ",") || size <= 0 {
		return 0, 0, false
	}
	a, b, _ := strings.Cut(spec, "-")
	switch {
	case a == "":
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		return max(0, size-n), size - 1, true
	case b == "":
		start, err := strconv.ParseInt(a, 10, 64)
		if err != nil || start >= size {
			return 0, 0, false
		}
		return start, size - 1, true
	default:
		start, err1 := strconv.ParseInt(a, 10, 64)
		end, err2 := strconv.ParseInt(b, 10, 64)
		if err1 != nil || err2 != nil || start > end || start >= size {
			return 0, 0, false
		}
		return start, min(end, size-1), true
	}
}

func setIf(h http.Header, key, value string) {
	if value != "" {
		h.Set(key, value)
	}
}

func writeXML(w http.ResponseWriter, v any) *s3Error {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(v)
	return nil
}

func internal(err error) *s3Error {
	return newErr(http.StatusInternalServerError, "InternalError", err.Error())
}
