package s3

import (
	"bufio"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/sqs"
)

// Notifier receives object events for buckets with EventBridge enabled.
type Notifier func(event map[string]any)

// API serves path-style S3 requests (http://127.0.0.1:4566/<bucket>/<key>).
// Signatures are not checked, so presigned URLs work as-is.
type API struct {
	Store       *Store
	Region      string
	Account     string
	EventBridge map[string]bool
	Notify      Notifier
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

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("x-amz-request-id", sqs.NewID())
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	rawBucket, rawKey, hasKey := strings.Cut(rest, "/")
	bucket, _ := url.PathUnescape(rawBucket)
	key, _ := url.PathUnescape(rawKey)
	query := r.URL.Query()

	var err *s3Error
	switch {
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
			return newErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		}
		w.Header().Set("x-amz-bucket-region", a.Region)
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodDelete:
		if err := a.Store.DeleteBucket(bucket); err != nil {
			if errors.Is(err, errNoSuchBucket) {
				return newErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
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
			return newErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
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
		for _, sub := range []string{"versioning", "acl", "cors", "policy", "lifecycle", "tagging", "uploads", "notification", "encryption"} {
			if _, ok := query[sub]; ok {
				return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement bucket "+sub)
			}
		}
		return a.listObjects(w, bucket, query)
	}
	return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement this bucket operation")
}

type listEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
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
	var contents []listEntry
	var prefixes []commonPrefix
	seenPrefix := map[string]bool{}
	truncated := false
	last := ""
	for _, key := range keys {
		if !strings.HasPrefix(key, prefix) || key <= after {
			continue
		}
		if delimiter != "" && strings.HasSuffix(after, delimiter) && strings.HasPrefix(key, after) {
			continue // inside a common prefix the previous page already returned
		}
		if len(contents)+len(prefixes) >= maxKeys {
			truncated = true
			break
		}
		if delimiter != "" {
			if i := strings.Index(key[len(prefix):], delimiter); i >= 0 {
				p := key[:len(prefix)+i+len(delimiter)]
				if !seenPrefix[p] {
					seenPrefix[p] = true
					prefixes = append(prefixes, commonPrefix{Prefix: maybeEncode(p, encode)})
					last = p
				}
				continue
			}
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
		out.StartAfter = query.Get("start-after")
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
	if err := xml.Unmarshal(body, &req); err != nil {
		return newErr(http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed")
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
			return newErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		}
		if existed {
			a.notify("Object Deleted", "DeleteObjects", bucket, Meta{Key: obj.Key})
		}
		if !req.Quiet {
			out.Deleted = append(out.Deleted, deleted{Key: obj.Key})
		}
	}
	return writeXML(w, out)
}

func (a *API) objectOp(w http.ResponseWriter, r *http.Request, bucket, key string, query url.Values) *s3Error {
	uploadID := query.Get("uploadId")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if uploadID != "" {
			return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement ListParts")
		}
		if _, ok := query["tagging"]; ok {
			return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement object tagging")
		}
		return a.getObject(w, r, bucket, key, query)
	case http.MethodPut:
		a.ensureBucket(bucket)
		if uploadID != "" {
			number, err := strconv.Atoi(query.Get("partNumber"))
			if err != nil || number < 1 || number > 10000 {
				return newErr(http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive")
			}
			etag, perr := a.Store.PutPart(uploadID, number, decodedBody(r))
			if perr != nil {
				return newErr(http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
			}
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			return nil
		}
		if source := r.Header.Get("x-amz-copy-source"); source != "" {
			return a.copyObject(w, r, bucket, key, source)
		}
		meta, err := a.Store.Put(bucket, metaFromHeaders(key, r.Header), decodedBody(r))
		if err != nil {
			return internal(err)
		}
		w.Header().Set("ETag", meta.ETag)
		w.WriteHeader(http.StatusOK)
		a.notify("Object Created", "PutObject", bucket, meta)
		return nil
	case http.MethodPost:
		if _, ok := query["uploads"]; ok {
			a.ensureBucket(bucket)
			id := strings.ReplaceAll(sqs.NewID(), "-", "")
			if err := a.Store.CreateUpload(id, bucket, metaFromHeaders(key, r.Header)); err != nil {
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
				return newErr(http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		existed, err := a.Store.Delete(bucket, key)
		if err != nil {
			return newErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		}
		if existed {
			a.notify("Object Deleted", "DeleteObject", bucket, Meta{Key: key})
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return newErr(http.StatusNotImplemented, "NotImplemented", "localaws does not implement this object operation")
}

func (a *API) getObject(w http.ResponseWriter, r *http.Request, bucket, key string, query url.Values) *s3Error {
	meta, file, err := a.Store.Open(bucket, key)
	if err != nil {
		if errors.Is(err, errNoSuchBucket) {
			return newErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		}
		return newErr(http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
	}
	defer file.Close()

	h := w.Header()
	h.Set("ETag", meta.ETag)
	h.Set("Last-Modified", meta.LastModified.UTC().Format(http.TimeFormat))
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
	// Presigned GETs may override response headers.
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
	if match := r.Header.Get("If-None-Match"); match != "" && match == meta.ETag {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if match := r.Header.Get("If-Match"); match != "" && match != meta.ETag {
		return newErr(http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	}

	start, end := int64(0), meta.Size-1
	status := http.StatusOK
	if rng := r.Header.Get("Range"); rng != "" && meta.Size > 0 {
		s, e, ok := parseRange(rng, meta.Size)
		if !ok {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", meta.Size))
			return newErr(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable")
		}
		start, end, status = s, e, http.StatusPartialContent
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, meta.Size))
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

func (a *API) copyObject(w http.ResponseWriter, r *http.Request, bucket, key, source string) *s3Error {
	source, _ = url.PathUnescape(strings.TrimPrefix(strings.SplitN(source, "?", 2)[0], "/"))
	srcBucket, srcKey, ok := strings.Cut(source, "/")
	if !ok {
		return newErr(http.StatusBadRequest, "InvalidArgument", "Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
	}
	srcMeta, file, err := a.Store.Open(srcBucket, srcKey)
	if err != nil {
		return newErr(http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
	}
	defer file.Close()
	meta := srcMeta
	meta.Key = key
	meta.ETag = ""
	if strings.EqualFold(r.Header.Get("x-amz-metadata-directive"), "REPLACE") {
		meta = metaFromHeaders(key, r.Header)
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
			PartNumber int `xml:"PartNumber"`
		} `xml:"Part"`
	}
	body, _ := io.ReadAll(decodedBody(r))
	if err := xml.Unmarshal(body, &req); err != nil {
		return newErr(http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed")
	}
	numbers := make([]int, 0, len(req.Parts))
	for _, p := range req.Parts {
		numbers = append(numbers, p.PartNumber)
	}
	if !sort.IntsAreSorted(numbers) {
		return newErr(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order.")
	}
	meta, err := a.Store.CompleteUpload(uploadID, numbers)
	if err != nil {
		if err.Error() == "InvalidPart" {
			return newErr(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found.")
		}
		return newErr(http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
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
	if detailType == "Object Created" {
		object["size"] = meta.Size
		object["etag"] = strings.Trim(meta.ETag, `"`)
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
		"detail": map[string]any{
			"version":           "0",
			"bucket":            map[string]any{"name": bucket},
			"object":            object,
			"request-id":        sqs.NewID(),
			"requester":         a.Account,
			"source-ip-address": "127.0.0.1",
			"reason":            reason,
		},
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
		if err != nil {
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
	if !ok || strings.Contains(spec, ",") {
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
