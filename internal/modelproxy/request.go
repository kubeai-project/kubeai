package modelproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"

	"github.com/kubeai-project/kubeai/internal/apiutils"
)

// proxyRequest keeps track of the state of a request that is to be proxied.
type proxyRequest struct {
	*apiutils.Request

	// r is the original request. It is stored here so that is can be cloned
	// and sent to the backend while preserving the original request body.
	http    *http.Request
	status  int
	attempt int
}

func (h *Handler) parseProxyRequest(r *http.Request) (*proxyRequest, error) {
	pr := &proxyRequest{
		http:   r,
		status: http.StatusOK,
	}

	var (
		query url.Values
		err   error
	)
	if r.URL.Path == apiutils.RealtimePath {
		query, err = url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return pr, fmt.Errorf("%w: parse query: %w", apiutils.ErrBadRequest, err)
		}
	} else {
		query = r.URL.Query()
	}

	apiReq, err := apiutils.ParseRequestWithQuery(r.Context(), h.modelClient, r.Body, r.URL.Path, query, r.Header)
	if err != nil {
		return pr, err
	}
	// The content length might have changed after the body was read and rewritten.
	r.ContentLength = apiReq.ContentLength
	pr.Request = apiReq

	return pr, nil
}

// sendErrorResponse sends an error response to the client and
// records the status code. If the status code is 5xx, the error
// message is not included in the response body.
func (pr *proxyRequest) sendErrorResponse(w http.ResponseWriter, status int, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	log.Printf("sending error response: %v: %v", status, msg)
	if pr.http.URL.Path == apiutils.MessagesPath {
		w.Header().Set("Content-Type", "application/json")
	}

	pr.setStatus(w, status)

	if status >= 500 {
		// Don't leak internal error messages to the client.
		msg = http.StatusText(status)
	}

	if pr.http.URL.Path == apiutils.MessagesPath {
		response := struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}{Type: "error"}
		response.Error.Type = anthropicErrorType(status)
		response.Error.Message = msg
		if err := json.NewEncoder(w).Encode(response); err != nil {
			log.Printf("error encoding messages error response: %v", err)
		}
		return
	}

	if err := json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{
		Error: msg,
	}); err != nil {
		log.Printf("error encoding error response: %v", err)
	}
}

func (pr *proxyRequest) setStatus(w http.ResponseWriter, code int) {
	pr.status = code
	w.WriteHeader(code)
}

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	default:
		if status >= 500 {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

// httpRequest returns a new http.Request that is a clone of the original
// request, preserving the original request body even if it was already
// read (i.e. if the body was inspected to determine the model).
func (pr *proxyRequest) httpRequest() *http.Request {
	clone := pr.http.Clone(pr.http.Context())
	if pr.http.URL.Path == apiutils.RealtimePath {
		urlCopy := *pr.http.URL
		q := urlCopy.Query()
		if pr.Adapter != "" {
			q.Set("model", pr.Adapter)
		} else {
			q.Set("model", pr.Model)
		}
		urlCopy.RawQuery = q.Encode()
		clone.URL = &urlCopy
	}
	if pr.Body != nil {
		clone.Body = io.NopCloser(bytes.NewReader(pr.Body))
		// The buffered body has a known ContentLength. Keeping the incoming
		// chunked encoding would hide it from servers that require that header,
		// including inference endpoints that read Content-Length explicitly.
		clone.TransferEncoding = nil
	}
	return clone
}
