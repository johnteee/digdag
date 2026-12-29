package server

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Undertow prefers gzip over raw DEFLATE at equal quality. Its wildcard
// selects identity, and a zero wildcard without another choice returns 406.
func responseEncoding(values []string) (string, bool) {
	var best string
	var quality float64
	var priority int
	allowed := true
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			name, param, weighted := strings.Cut(item, ";")
			name = strings.TrimSpace(name)
			q := 1.0
			if weighted {
				weight, ok := strings.CutPrefix(strings.TrimSpace(param), "q=")
				n, err := strconv.ParseFloat(weight, 64)
				if !ok || err != nil || !(n >= 0 && n <= 1) {
					continue
				}
				q = n
			}
			var rank int
			switch name {
			case "gzip":
				rank = 3
			case "deflate":
				rank = 2
			case "*", "identity":
				if name == "*" && q == 0 {
					allowed = false
				}
				name, rank = "identity", 1
			default:
				continue
			}
			if q > 0 && (q > quality || q == quality && rank > priority) {
				best, quality, priority = name, q, rank
			}
		}
	}
	return best, allowed || best != ""
}

// Delay commitment until the first body write. An empty route error has
// neither a Content-Encoding header nor a compressed empty stream.
type encodedResponse struct {
	http.ResponseWriter
	encoding string
	head     bool
	status   int
	started  bool
	stream   io.WriteCloser
}

var gzipWriters, deflateWriters sync.Pool

func (w *encodedResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *encodedResponse) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !w.started {
		w.started = true
		w.Header().Set("Content-Encoding", w.encoding)
		if w.encoding != "identity" {
			w.Header().Del("Content-Length")
		}
		w.WriteHeader(http.StatusOK)
		w.ResponseWriter.WriteHeader(w.status)
		if w.head {
			return len(p), nil
		}
		switch w.encoding {
		case "gzip":
			z, _ := gzipWriters.Get().(*gzip.Writer)
			if z == nil {
				z = gzip.NewWriter(w.ResponseWriter)
			} else {
				z.Reset(w.ResponseWriter)
			}
			w.stream = z
		case "deflate":
			z, _ := deflateWriters.Get().(*flate.Writer)
			if z == nil {
				z, _ = flate.NewWriter(w.ResponseWriter, flate.DefaultCompression)
			} else {
				z.Reset(w.ResponseWriter)
			}
			w.stream = z
		}
	}
	if w.head {
		return len(p), nil
	}
	if w.stream == nil {
		return w.ResponseWriter.Write(p)
	}
	return w.stream.Write(p)
}

func (w *encodedResponse) finish() {
	if w.stream == nil {
		if w.status != 0 && !w.started {
			w.ResponseWriter.WriteHeader(w.status)
		}
		return
	}
	if err := w.stream.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
	switch z := w.stream.(type) {
	case *gzip.Writer:
		z.Reset(nil)
		gzipWriters.Put(z)
	case *flate.Writer:
		z.Reset(nil)
		deflateWriters.Put(z)
	}
}

// Both the coded bytes and the decoded body must fit the route limit. A
// successful JSON read or upload must consume exactly one complete stream.
func decodeRequest(w http.ResponseWriter, r *http.Request, limit int64, discardBody bool) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	values := r.Header.Values("Content-Encoding")
	if len(values) == 0 || len(values) == 1 && values[0] == "identity" {
		return nil
	}
	if len(values) != 1 || values[0] != "gzip" && values[0] != "deflate" {
		return &apiError{415, "unsupported Content-Encoding"}
	}
	src := bufio.NewReader(r.Body)
	z, err := decompressHTTP(src, values[0])
	if err != nil {
		return errors.New("invalid compressed request")
	}
	r.Body = http.MaxBytesReader(w, &compressedRequest{z, src}, limit)
	r.ContentLength = -1
	r.Header.Del("Content-Length")
	r.Header.Del("Content-Encoding")
	// Bodyless mutations would otherwise commit before deflate errors,
	// gzip checksums, trailing bytes or the decoded size could be checked.
	if discardBody {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			r.Body.Close()
			return errors.New("invalid compressed request")
		}
	}
	return nil
}

func decompressHTTP(src io.Reader, encoding string) (io.ReadCloser, error) {
	if encoding == "deflate" {
		return flate.NewReader(src), nil
	}
	z, err := gzip.NewReader(src)
	if err != nil {
		return nil, err
	}
	z.Multistream(false)
	return z, nil
}

type compressedRequest struct {
	io.ReadCloser
	src *bufio.Reader
}

func (r *compressedRequest) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err == io.EOF {
		if _, end := r.src.Peek(1); end != io.EOF {
			return n, errors.New("trailing compressed request data")
		}
	}
	return n, err
}
