package apiutils

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	anthropicv1 "github.com/kubeai-project/kubeai/api/anthropic/v1"
	k8sv1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	openaiv1 "github.com/kubeai-project/kubeai/api/openai/v1"
)

var (
	ErrBadRequest    = fmt.Errorf("bad request")
	ErrModelNotFound = fmt.Errorf("model not found")
)

// MessagesPath is the native Anthropic Messages endpoint on model servers.
const MessagesPath = "/v1/messages"

// RealtimePath is the OpenAI Realtime WebSocket endpoint on model servers.
const RealtimePath = "/v1/realtime"

// MaxMessagesBodyBytes bounds routing and retry buffering for Messages requests.
const MaxMessagesBodyBytes int64 = 32 << 20

// modelRequest represents a request that will be made to a given model.
type modelRequest interface {
	GetModel() string
	SetModel(string)
}

// inferenceRequest should be implemented by inference requests so that
// prefixes can be examined to make routing decisions.
type inferenceRequest interface {
	Prefix(int) string
}

type Request struct {
	Body         []byte
	modelRequest modelRequest

	Selectors []string

	ID string

	// RequestedModel is the model name requested by the client.
	// This might contain the adapter name as well.
	RequestedModel string

	Model   string
	Adapter string

	// ModelNamespace is the namespace of the Model that the request was
	// resolved to. Model names are only unique within a namespace.
	ModelNamespace string

	LoadBalancing k8sv1.LoadBalancing

	Prefix string

	ContentLength int64
}

type ModelClient interface {
	LookupModel(ctx context.Context, model, adapter string, selectors []string) (*k8sv1.Model, error)
}

func ParseRequest(ctx context.Context, client ModelClient, body io.Reader, path string, headers http.Header) (*Request, error) {
	var query url.Values
	if basePath, rawQuery, hasQuery := strings.Cut(path, "?"); hasQuery {
		path = basePath
		parsed, err := url.ParseQuery(rawQuery)
		if err != nil {
			return nil, fmt.Errorf("%w: parse query: %w", ErrBadRequest, err)
		}
		query = parsed
	}
	return ParseRequestWithQuery(ctx, client, body, path, query, headers)
}

func ParseRequestWithQuery(ctx context.Context, client ModelClient, body io.Reader, path string, query url.Values, headers http.Header) (*Request, error) {
	r := &Request{
		ID: uuid.New().String(),
	}

	r.Selectors = headers.Values("X-Label-Selector")

	if path == RealtimePath {
		models := query["model"]
		if len(models) > 1 {
			return nil, fmt.Errorf("%w: reading model from query: duplicate 'model' query parameter", ErrBadRequest)
		}
		var rawModel string
		if len(models) == 1 {
			rawModel = models[0]
		}
		model := strings.TrimSpace(rawModel)
		if model == "" {
			return nil, fmt.Errorf("%w: reading model from query: missing 'model' query parameter", ErrBadRequest)
		}
		r.RequestedModel = model
		r.Model, r.Adapter = SplitModelAdapter(model)
		if err := r.lookupModel(ctx, client, path); err != nil {
			return nil, err
		}
		return r, nil
	}

	// Parse media type (with params - which are used for multipart form data)
	var (
		contentType = headers.Get("Content-Type")
		mediaType   string
		mediaParams map[string]string
	)
	if contentType == "" {
		mediaType = "application/json"
		mediaParams = map[string]string{}
	} else {
		var err error
		mediaType, mediaParams, err = mime.ParseMediaType(contentType)
		if err != nil {
			return nil, fmt.Errorf("%w: parse media type: %w", ErrBadRequest, err)
		}
	}

	if path == MessagesPath && mediaType != "application/json" {
		return nil, fmt.Errorf("%w: messages requires application/json", ErrBadRequest)
	}
	if path == SystemOnePath {
		if err := r.readSystemOneBody(body, mediaType, mediaParams); err != nil {
			return nil, err
		}
	} else {
		switch mediaType {
		// Multipart form data is used for endpoints that accept file uploads:
		case "multipart/form-data":
			if err := r.readyMultiPartBody(body, mediaParams); err != nil {
				return nil, fmt.Errorf("%w: reading multipart form data: %w", ErrBadRequest, err)
			}

		// Assume "application/json":
		default:
			if err := r.readJSONBody(body, path); err != nil {
				return nil, fmt.Errorf("%w: reading model from body: %w", ErrBadRequest, err)
			}
		}
	}

	if err := r.lookupModel(ctx, client, path); err != nil {
		return nil, err
	}

	return r, nil
}

func (r *Request) readyMultiPartBody(body io.Reader, mediaParams map[string]string) error {
	boundary := mediaParams["boundary"]
	if boundary == "" {
		return fmt.Errorf("no boundary specified in multipart form data")
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	// Keep the same boundary as the initial request (probably not necessary)
	mw.SetBoundary(boundary)

	// Iterate over the parts of the multipart form data:
	// - If the part is named "model", save the value to the proxy request.
	// - Otherwise, just copy the part to the new multipart writer.
	mr := multipart.NewReader(body, boundary)
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("interating over multipart form: %w", err)
		}

		if p.FormName() == "model" {
			value, err := io.ReadAll(p)
			if err != nil {
				return fmt.Errorf("reading multipart form value: %w", err)
			}
			r.Model, r.Adapter = SplitModelAdapter(string(value))
			r.RequestedModel = string(value)
			// WORKAROUND ALERT:
			// Omit the "model" field from the proxy request to avoid FasterWhisper validation issues:
			// See https://github.com/fedirz/faster-whisper-server/issues/71
			continue
		}

		// Copy the part to the new multipart writer.
		pp, err := mw.CreatePart(p.Header)
		if err != nil {
			return fmt.Errorf("creating part: %w", err)
		}
		if _, err := io.Copy(pp, p); err != nil {
			return fmt.Errorf("copying part: %w", err)
		}
	}

	// Fully write to buffer.
	if err := mw.Close(); err != nil {
		return fmt.Errorf("closing multipart writer: %w", err)
	}
	r.Body = buf.Bytes()
	// Set a new content length based on the new body - which had the "model" field removed.
	r.ContentLength = int64(len(r.Body))

	return nil
}

func (r *Request) readJSONBody(body io.Reader, path string) error {
	switch path {
	case "/v1/completions":
		r.modelRequest = &openaiv1.CompletionRequest{}
	case "/v1/chat/completions":
		r.modelRequest = &openaiv1.ChatCompletionRequest{}
	case "/v1/embeddings":
		r.modelRequest = &openaiv1.EmbeddingRequest{}
	case "/v1/rerank":
		r.modelRequest = &openaiv1.RerankRequest{}
	case "/v1/classify":
		r.modelRequest = &openaiv1.ClassifyRequest{}
	case "/v1/responses":
		r.modelRequest = &openaiv1.ResponsesRequest{}
	case MessagesPath:
		r.modelRequest = &anthropicv1.MessagesRequest{}
	default:
		return fmt.Errorf("unknown path: %q", path)
	}

	if path == MessagesPath {
		body = io.LimitReader(body, MaxMessagesBodyBytes+1)
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("reading: %w", err)
	}
	if path == MessagesPath && int64(len(raw)) > MaxMessagesBodyBytes {
		return ErrRequestTooLarge
	}

	if err := json.Unmarshal(raw, r.modelRequest); err != nil {
		return fmt.Errorf("decoding: %w", err)
	}

	if r.modelRequest.GetModel() == "" || (path == MessagesPath && strings.TrimSpace(r.modelRequest.GetModel()) == "") {
		return errors.New("missing 'model' field")
	}

	r.RequestedModel = r.modelRequest.GetModel()
	r.Model, r.Adapter = SplitModelAdapter(r.RequestedModel)

	if r.Adapter != "" {
		// vLLM expects the adapter to be in the model field.
		r.modelRequest.SetModel(r.Adapter)

		rewritten, err := json.Marshal(r.modelRequest)
		if err != nil {
			return fmt.Errorf("remarshalling: %w", err)
		}
		r.Body = rewritten
	} else {
		// Preserve the original body bytes. Re-serializing shuffles JSON map
		// key order (e.g. tool JSON schemas typed as `any`), which changes the
		// rendered prompt on every request and breaks prompt caching in
		// downstream inference servers.
		r.Body = raw
	}
	r.ContentLength = int64(len(r.Body))

	return nil
}

func (r *Request) lookupModel(ctx context.Context, client ModelClient, path string) error {
	model, err := client.LookupModel(ctx, r.Model, r.Adapter, r.Selectors)
	if err != nil {
		return fmt.Errorf("lookup model: %w", err)
	}
	if model == nil {
		return fmt.Errorf("%w: %q", ErrModelNotFound, r.RequestedModel)
	}
	if path == MessagesPath && !slices.Contains(model.Spec.Features, k8sv1.ModelFeatureTextGeneration) {
		return fmt.Errorf("%w: model does not declare the TextGeneration feature", ErrBadRequest)
	}
	if path == SystemOnePath {
		switch model.Spec.Engine {
		case k8sv1.OLlamaEngine, k8sv1.VLLMEngine, k8sv1.LlamaCppEngine, k8sv1.SGLangEngine:
		default:
			return fmt.Errorf("%w: systemone supports only OLlama, VLLM, LlamaCpp and SGLang engines", ErrBadRequest)
		}
		if !slices.Contains(model.Spec.Features, k8sv1.ModelFeatureSystemOne) {
			return fmt.Errorf("%w: model does not declare the SystemOne feature", ErrBadRequest)
		}
	}

	r.ModelNamespace = model.Namespace
	r.LoadBalancing = model.Spec.LoadBalancing

	if infReq, ok := r.modelRequest.(inferenceRequest); ok {
		if r.LoadBalancing.Strategy == k8sv1.PrefixHashStrategy && r.modelRequest != nil {
			r.Prefix = infReq.Prefix(r.LoadBalancing.PrefixHash.PrefixCharLength)
		}
	}

	return nil
}

// firstNChars returns the first n characters of a string.
// This function is needed because Go's string indexing is based on bytes, not runes.
func firstNChars(s string, n int) string {
	runes := []rune(s)
	return string(runes[:min(n, len(runes))])
}
