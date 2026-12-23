package embeddings

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	// GeminiBaseURL is the public Gemini API base, including its version prefix.
	GeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// GeminiDefaultModel is Gemini Embedding 2.
	GeminiDefaultModel = "gemini-embedding-2"
	// GeminiDefaultDimensions is the model's full output size.
	GeminiDefaultDimensions = 3072
	// GeminiPreprocessing names the task-prefix formatting below.
	GeminiPreprocessing = "gemini-retrieval-prefix-v1"

	geminiMinDimensions = 128
	geminiProvider      = "gemini"
)

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// GeminiConfig configures the native Gemini adapter.
type GeminiConfig struct {
	APIKey string // required, sent only as x-goog-api-key
	// BaseURL defaults to GeminiBaseURL.
	BaseURL string
	// Model defaults to GeminiDefaultModel; a "models/" prefix is accepted.
	Model string
	// Dimensions defaults to GeminiDefaultDimensions; 128 to 3072.
	Dimensions int
	Timeout    time.Duration
}

// Gemini embeds through the native batchEmbedContents REST method.
type Gemini struct {
	key      string
	endpoint string
	model    string
	profile  Profile
	client   *http.Client
}

// NewGemini validates cfg without contacting the provider.
func NewGemini(cfg GeminiConfig) (*Gemini, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("embeddings: gemini API key is required")
	}
	if err := checkSecret(cfg.APIKey); err != nil {
		return nil, err
	}
	base, err := canonicalBase(defaultString(cfg.BaseURL, GeminiBaseURL))
	if err != nil {
		return nil, err
	}
	model := strings.TrimPrefix(defaultString(cfg.Model, GeminiDefaultModel), "models/")
	if !modelName.MatchString(model) {
		return nil, errors.New("embeddings: invalid gemini model name")
	}
	dims := cfg.Dimensions
	if dims == 0 {
		dims = GeminiDefaultDimensions
	}
	if dims < geminiMinDimensions || dims > GeminiDefaultDimensions {
		return nil, errors.New("embeddings: gemini dimensions must be between 128 and 3072")
	}
	timeout, err := checkTimeout(cfg.Timeout)
	if err != nil {
		return nil, err
	}
	return &Gemini{
		key:      cfg.APIKey,
		endpoint: base + "/models/" + model + ":batchEmbedContents",
		model:    model,
		profile: Profile{Provider: geminiProvider, Endpoint: base, Model: model, Dimensions: dims,
			RequestDimensions: true, Preprocessing: GeminiPreprocessing},
		client: newClient(timeout),
	}, nil
}

// Profile returns the vector space identity.
func (g *Gemini) Profile() Profile { return g.profile }

// geminiText applies the documented Embedding 2 retrieval prefixes; the model takes no
// task_type field. Passages have no title yet.
func geminiText(p Purpose, text string) string {
	if p == Query {
		return "task: search result | query: " + text
	}
	return "title: none | text: " + text
}

type geminiPart struct {
	Text string `json:"text"`
}

type geminiContent struct {
	Parts []geminiPart `json:"parts"`
}

// Wire format per the v1beta discovery document, revision 20261218
// (https://generativelanguage.googleapis.com/$discovery/rest?version=v1beta):
// batchEmbedContents takes requests[] of EmbedContentRequest and answers
// embeddings[].values in request order. The top-level outputDimensionality is
// deprecated in favour of embedContentConfig, and autoTruncate is sent as false so
// an over-long input fails instead of being embedded truncated.
type geminiRequest struct {
	Model   string        `json:"model"`
	Content geminiContent `json:"content"`
	Config  geminiConfig  `json:"embedContentConfig"`
}

type geminiConfig struct {
	OutputDimensionality int  `json:"outputDimensionality"`
	AutoTruncate         bool `json:"autoTruncate"`
}

type geminiResponse struct {
	Embeddings responseRows[struct {
		Values vector `json:"values"`
	}] `json:"embeddings"`
}

// Embed returns one vector per text. Gemini answers positionally, so only the count
// can be checked for correspondence.
func (g *Gemini) Embed(ctx context.Context, purpose Purpose, texts []string) ([][]float32, error) {
	if err := checkInput(g.profile, purpose, texts); err != nil {
		return nil, err
	}
	reqs := make([]geminiRequest, len(texts))
	for i, t := range texts {
		reqs[i] = geminiRequest{Model: "models/" + g.model,
			Content: geminiContent{Parts: []geminiPart{{Text: geminiText(purpose, t)}}},
			Config:  geminiConfig{OutputDimensionality: g.profile.Dimensions}}
	}
	var out geminiResponse
	header := http.Header{"X-Goog-Api-Key": {g.key}}
	if err := post(ctx, g.client, geminiProvider, g.endpoint, header,
		map[string]any{"requests": reqs}, &out, responseLimit(len(texts), g.profile.Dimensions)); err != nil {
		return nil, err
	}
	if len(out.Embeddings) != len(texts) {
		return nil, invalid(geminiProvider, "response count does not match input")
	}
	vecs := make([][]float32, len(texts))
	for i, e := range out.Embeddings {
		if err := checkVector(geminiProvider, e.Values, g.profile.Dimensions); err != nil {
			return nil, err
		}
		vecs[i] = e.Values
	}
	return vecs, nil
}

func defaultString(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
