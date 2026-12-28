package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sympllate/translator/internal/config"
	"github.com/sympllate/translator/internal/logger"
	"github.com/sympllate/translator/internal/translation"
)

type TranslateRequest = translation.TranslateRequest
type TranslateResult = translation.TranslateResult

const ollamaRequestTokenOverhead = 256

var errGenerationLength = errors.New("Ollama reached its generation limit before completing the translation")

type Client struct {
	endpoint           string
	model              string
	keepAlive          string
	numCtx             int
	numPredict         int
	temperature        float64
	maxInputCharacters int
	httpClient         *http.Client
	requestMu          sync.Mutex
}

func New(cfg config.OllamaConfig, maxInputCharacters int) (*Client, error) {
	base, err := url.Parse(strings.TrimRight(cfg.BaseURL, "/"))
	if err != nil || base.Host == "" || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, errors.New("invalid Ollama address")
	}
	return &Client{
		endpoint: base.String() + "/api/generate", model: cfg.Model, keepAlive: cfg.KeepAlive,
		numCtx: cfg.NumCtx, numPredict: cfg.NumPredict, temperature: cfg.Temperature,
		maxInputCharacters: maxInputCharacters, httpClient: &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second},
	}, nil
}

type generateRequest struct {
	Model     string          `json:"model"`
	Prompt    string          `json:"prompt"`
	Images    []string        `json:"images,omitempty"`
	Stream    bool            `json:"stream"`
	KeepAlive string          `json:"keep_alive,omitempty"`
	Options   generateOptions `json:"options"`
}

type generateOptions struct {
	Temperature float64 `json:"temperature"`
	NumCtx      int     `json:"num_ctx"`
	NumPredict  int     `json:"num_predict"`
}

type generateResponse struct {
	Response   string `json:"response"`
	Error      string `json:"error,omitempty"`
	DoneReason string `json:"done_reason"`
}

type responseMode int

const (
	rawCompletion responseMode = iota
	textTranslation
	imageTranslation
)

func (c *Client) BatchBlockTranslator() translation.BatchBlockTranslator { return c }

func (c *Client) Translate(ctx context.Context, req TranslateRequest) (TranslateResult, error) {
	if err := translation.ValidateRequest(req, c.maxInputCharacters); err != nil {
		return TranslateResult{}, err
	}
	emptyRequest := req
	emptyRequest.Text = ""
	requestOverhead, err := c.requestTokenEstimate(emptyRequest)
	if err != nil {
		return TranslateResult{}, err
	}
	budget := c.inputTokenBudget()
	text, err := translation.TranslateLongText(ctx, req, translation.LongTextOptions{
		RequestFits:   c.requestFits,
		TranslateOnce: c.translateOnce,
		ContextOverflow: func(err error) error {
			if errors.Is(err, errGenerationLength) {
				return errGenerationLength
			}
			return nil
		},
		SuggestedChunkSize: func(text string, measuredTokens int) int {
			chunkRunes := translation.SuggestedChunkRunes(text, measuredTokens, budget, requestOverhead)
			// Ollama's preflight always provides an estimate. Zero here means
			// the model reached its output limit and the splitter is retrying.
			if measuredTokens == 0 {
				logger.Sympllate.Debugf("Ollama translation retry with smaller fragments: reason=length source_runes=%d max_chunk_runes=%d num_predict=%d", utf8.RuneCountInString(text), chunkRunes, c.numPredict)
			}
			return chunkRunes
		},
	})
	if err != nil {
		if errors.Is(err, errGenerationLength) {
			logger.Sympllate.Warnf("Ollama translation failed: reason=length source_runes=%d num_ctx=%d num_predict=%d", utf8.RuneCountInString(req.Text), c.numCtx, c.numPredict)
		}
		return TranslateResult{}, err
	}
	return TranslateResult{Text: text}, nil
}

func (c *Client) TranslateBatchBlockUnsplit(ctx context.Context, req TranslateRequest) (string, error) {
	if utf8.RuneCountInString(req.Text) > c.maxInputCharacters {
		return "", translation.ErrUnsplitBlockLimit
	}
	if err := translation.ValidateRequest(req, c.maxInputCharacters); err != nil {
		return "", err
	}
	fits, estimate, err := c.requestFits(ctx, req)
	if err != nil {
		return "", err
	}
	if !fits {
		logger.Sympllate.Debugf("Ollama marked block needs fragment translation: reason=input_budget estimated_tokens=%d input_budget=%d", estimate, c.inputTokenBudget())
		return "", translation.ErrUnsplitBlockLimit
	}
	text, err := c.translateOnce(ctx, req)
	if errors.Is(err, errGenerationLength) {
		logger.Sympllate.Debugf("Ollama marked block needs fragment translation: reason=length estimated_tokens=%d num_predict=%d", estimate, c.numPredict)
		return "", translation.ErrUnsplitBlockLimit
	}
	if err != nil {
		return "", err
	}
	return translation.CleanResultForSource(text, req.Text), nil
}

func (c *Client) translateOnce(ctx context.Context, req TranslateRequest) (string, error) {
	prompt, err := BuildPrompt(req.Text, req.Source, req.Target)
	if err != nil {
		return "", err
	}
	return c.complete(ctx, prompt, textTranslation)
}

func (c *Client) requestFits(_ context.Context, req TranslateRequest) (bool, int, error) {
	estimate, err := c.requestTokenEstimate(req)
	if err != nil {
		return false, 0, err
	}
	return estimate <= c.inputTokenBudget(), estimate, nil
}

func (c *Client) requestTokenEstimate(req TranslateRequest) (int, error) {
	encoded, err := json.Marshal(req.Text)
	if err != nil {
		return 0, err
	}
	// Count JSON escaping in the source and retain the conservative fixed
	// prompt allowance used by the Local generic profile.
	return len(encoded) + ollamaRequestTokenOverhead, nil
}

func (c *Client) inputTokenBudget() int {
	return translation.SafeInputTokenBudget(c.numCtx, c.numPredict)
}

// Complete runs a caller-provided prompt and returns the model's completion.
func (c *Client) Complete(ctx context.Context, prompt string) (string, error) {
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("model prompt is empty")
	}
	return c.complete(ctx, prompt, rawCompletion)
}

func (c *Client) complete(ctx context.Context, prompt string, mode responseMode) (string, error) {
	result, err := c.generate(ctx, generateRequest{Model: c.model, Prompt: prompt, Stream: false, KeepAlive: c.keepAlive, Options: c.options()}, mode)
	if err != nil {
		return "", err
	}
	return result.Text, nil
}

func (c *Client) TranslateImage(ctx context.Context, req translation.ImageTranslateRequest) (translation.ImageTranslateResult, error) {
	validated, err := translation.ValidateImageRequest(req)
	if err != nil {
		return translation.ImageTranslateResult{}, err
	}
	prompt, err := translation.BuildImagePrompt(req.Source, req.Target)
	if err != nil {
		return translation.ImageTranslateResult{}, err
	}
	result, err := c.generate(ctx, generateRequest{
		Model: c.model, Prompt: prompt, Images: []string{validated.DataBase64}, Stream: false,
		KeepAlive: c.keepAlive, Options: c.options(),
	}, imageTranslation)
	if err != nil {
		if isUnsupportedVisionError(err) {
			return translation.ImageTranslateResult{}, fmt.Errorf("the configured Ollama model %q does not support image input: %w", c.model, err)
		}
		return translation.ImageTranslateResult{}, err
	}
	return translation.ImageTranslateResult{Text: translation.NormalizeImageTranslation(result.Text)}, nil
}

func (c *Client) ImageCapability() translation.ImageCapability {
	return translation.ImageCapability{Supported: true}
}

func (c *Client) ProviderName() string { return "ollama" }

func (c *Client) options() generateOptions {
	return generateOptions{Temperature: c.temperature, NumCtx: c.numCtx, NumPredict: c.numPredict}
}

func (c *Client) generate(ctx context.Context, request generateRequest, mode responseMode) (TranslateResult, error) {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	payload, err := json.Marshal(request)
	if err != nil {
		return TranslateResult{}, fmt.Errorf("marshal Ollama request: %w", err)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return TranslateResult{}, fmt.Errorf("create Ollama request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return TranslateResult{}, errors.New("Ollama did not respond in time")
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return TranslateResult{}, context.Canceled
		}
		return TranslateResult{}, fmt.Errorf("Ollama is unavailable at %s: %w", c.endpoint, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return TranslateResult{}, fmt.Errorf("read Ollama response: %w", err)
	}
	return parseResponse(response.StatusCode, body, mode)
}

func BuildPrompt(text, source, target string) (string, error) {
	return translation.BuildPrompt(text, source, target)
}

func ParseResponse(statusCode int, body []byte) (TranslateResult, error) {
	return parseResponse(statusCode, body, rawCompletion)
}

func ParseImageResponse(statusCode int, body []byte) (translation.ImageTranslateResult, error) {
	result, err := parseResponse(statusCode, body, imageTranslation)
	if err != nil {
		return translation.ImageTranslateResult{}, err
	}
	return translation.ImageTranslateResult{Text: translation.NormalizeImageTranslation(result.Text)}, nil
}

func parseResponse(statusCode int, body []byte, mode responseMode) (TranslateResult, error) {
	var decoded generateResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		if statusCode < 200 || statusCode >= 300 {
			return TranslateResult{}, fmt.Errorf("Ollama returned HTTP %d and an invalid response", statusCode)
		}
		return TranslateResult{}, fmt.Errorf("Ollama returned invalid JSON: %w", err)
	}
	if statusCode < 200 || statusCode >= 300 {
		message := strings.TrimSpace(decoded.Error)
		if message == "" {
			message = strings.TrimSpace(decoded.Response)
		}
		if message == "" {
			message = http.StatusText(statusCode)
		}
		return TranslateResult{}, fmt.Errorf("Ollama returned HTTP %d: %s", statusCode, message)
	}
	if decoded.Error != "" {
		return TranslateResult{}, errors.New(decoded.Error)
	}
	if mode == textTranslation && decoded.DoneReason == "length" {
		return TranslateResult{}, errGenerationLength
	}
	result := translation.CleanResult(decoded.Response)
	if result == "" && mode != imageTranslation {
		return TranslateResult{}, errors.New("Ollama returned an empty translation")
	}
	return TranslateResult{Text: result}, nil
}

func isUnsupportedVisionError(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "does not support image") ||
		strings.Contains(message, "image input is not supported") ||
		strings.Contains(message, "does not support images")
}
