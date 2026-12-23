package embeddings

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
)

const (
	// OpenAIPreprocessing means texts are sent unchanged.
	OpenAIPreprocessing = "plain-v1"

	openAIProvider = "openai-compatible"
)

// OpenAIConfig configures an OpenAI-compatible POST {BaseURL}/embeddings adapter.
type OpenAIConfig struct {
	// BaseURL includes any version prefix, such as https://api.openai.com/v1 or
	// http://localhost:11434/v1.
	BaseURL string
	Model   string
	// APIKey is optional; when set it is sent as a bearer token.
	APIKey string
	// Dimensions is the exact expected vector length.
	Dimensions int
	// SendDimensions sends Dimensions as the "dimensions" request field. Enable it
	// only for models that support shortened output.
	SendDimensions bool
	Timeout        time.Duration
}

// OpenAI embeds through an OpenAI-compatible embeddings endpoint.
type OpenAI struct {
	key      string
	endpoint string
	profile  Profile
	client   *http.Client
}

// NewOpenAI validates cfg without contacting the provider.
func NewOpenAI(cfg OpenAIConfig) (*OpenAI, error) {
	base, err := canonicalBase(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	if cfg.Model == "" || len(cfg.Model) > 256 || strings.TrimSpace(cfg.Model) != cfg.Model ||
		strings.IndexFunc(cfg.Model, unicode.IsControl) >= 0 {
		return nil, errors.New("embeddings: invalid model name")
	}
	if err := checkSecret(cfg.APIKey); err != nil {
		return nil, err
	}
	if cfg.Dimensions <= 0 || cfg.Dimensions > maxDimensions {
		return nil, errors.New("embeddings: dimensions must be between 1 and 65536")
	}
	timeout, err := checkTimeout(cfg.Timeout)
	if err != nil {
		return nil, err
	}
	return &OpenAI{
		key:      cfg.APIKey,
		endpoint: base + "/embeddings",
		profile: Profile{Provider: openAIProvider, Endpoint: base, Model: cfg.Model, Dimensions: cfg.Dimensions,
			RequestDimensions: cfg.SendDimensions, Preprocessing: OpenAIPreprocessing},
		client: newClient(timeout),
	}, nil
}

// Profile returns the vector space identity.
func (o *OpenAI) Profile() Profile { return o.profile }

type openAIRequest struct {
	Model      string   `json:"model"`
	Input      []string `json:"input"`
	Dimensions int      `json:"dimensions,omitempty"`
}

type openAIResponse struct {
	Data responseRows[struct {
		Index     *int   `json:"index"`
		Embedding vector `json:"embedding"`
	}] `json:"data"`
}

// Embed returns one vector per text, reordered by the response indices. Purpose does
// not change the request: generic endpoints have no standard query/passage field.
func (o *OpenAI) Embed(ctx context.Context, purpose Purpose, texts []string) ([][]float32, error) {
	if err := checkInput(o.profile, purpose, texts); err != nil {
		return nil, err
	}
	body := openAIRequest{Model: o.profile.Model, Input: texts}
	if o.profile.RequestDimensions {
		body.Dimensions = o.profile.Dimensions
	}
	header := http.Header{}
	if o.key != "" {
		header.Set("Authorization", "Bearer "+o.key)
	}
	var out openAIResponse
	if err := post(ctx, o.client, openAIProvider, o.endpoint, header, body, &out,
		responseLimit(len(texts), o.profile.Dimensions)); err != nil {
		return nil, err
	}
	if len(out.Data) != len(texts) {
		return nil, invalid(openAIProvider, "response count does not match input")
	}
	vecs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index == nil || *d.Index < 0 || *d.Index >= len(texts) || vecs[*d.Index] != nil {
			return nil, invalid(openAIProvider, "response indices do not match input")
		}
		if err := checkVector(openAIProvider, d.Embedding, o.profile.Dimensions); err != nil {
			return nil, err
		}
		vecs[*d.Index] = d.Embedding
	}
	return vecs, nil
}
