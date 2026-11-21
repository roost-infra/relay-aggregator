package deepseek

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/JingxuanC/relay-aggregator/internal/tools"
)

// defaultSearchCount is the result count used when the model omits count.
const defaultSearchCount = 5

// maxSearchCount is the largest count sent to DeepSeek.
const maxSearchCount = 20

// searchItem is the tolerant view of one DeepSeek search result. The provider
// accepts the common field spellings so a small upstream schema revision does
// not break the tool loop.
type searchItem struct {
	Title       string `json:"title"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Link        string `json:"link"`
	Content     string `json:"content"`
	Text        string `json:"text"`
	Snippet     string `json:"snippet"`
	Description string `json:"description"`
	Summary     string `json:"summary"`
	PublishedAt string `json:"published_at"`
}

func (item searchItem) title() string {
	return firstNonEmpty(item.Title, item.Name)
}

func (item searchItem) url() string {
	return firstNonEmpty(item.URL, item.Link)
}

func (item searchItem) content() string {
	return firstNonEmpty(item.Content, item.Text, item.Snippet, item.Description, item.Summary)
}

type searchEnvelope struct {
	Results []searchItem `json:"results"`
	Data    []searchItem `json:"data"`
	Items   []searchItem `json:"items"`
	Answer  string       `json:"answer"`
}

func (p *Provider) search(ctx context.Context, call tools.Call) (tools.Result, error) {
	var input struct {
		Query       string `json:"query"`
		Count       int    `json:"count"`
		NeedContent *bool  `json:"need_content"`
	}
	if err := decodeInput(call.Input, &input); err != nil {
		return tools.Result{Content: tools.ErrorContent("search", tools.ErrorCodeInvalidArguments, "search arguments must be a JSON object with a query"), ErrorCode: tools.ErrorCodeInvalidArguments}, nil
	}
	query := strings.TrimSpace(input.Query)
	if query == "" {
		return tools.Result{Content: tools.ErrorContent("search", tools.ErrorCodeInvalidArguments, "query is required"), ErrorCode: tools.ErrorCodeInvalidArguments}, nil
	}
	count := input.Count
	if count <= 0 {
		count = defaultSearchCount
	}
	if count > maxSearchCount {
		count = maxSearchCount
	}
	needContent := input.NeedContent != nil && *input.NeedContent

	payload := map[string]any{
		"query":        query,
		"count":        count,
		"need_content": needContent,
	}
	data, status, callErr := p.post(ctx, "/v1/tools/search", payload)
	if callErr != nil {
		return failureResult("search", callErr), nil
	}
	items, answer, err := decodeSearchResponse(data)
	if err != nil {
		return tools.Result{
			Content:    tools.ErrorContent("search", tools.ErrorCodeInvalidResponse, "tool provider returned an invalid search response"),
			HTTPStatus: status,
			ErrorCode:  tools.ErrorCodeInvalidResponse,
		}, nil
	}
	results := compactSearchResults(items, searchContentLimit)
	result := map[string]any{
		"ok":      true,
		"tool":    "search",
		"query":   query,
		"results": results,
	}
	if answer = strings.TrimSpace(answer); answer != "" {
		result["answer"] = tools.TruncateText(answer, 4000)
	}
	content, err := tools.MarshalResult(result)
	if err != nil {
		return tools.Result{Content: tools.ErrorContent("search", tools.ErrorCodeProviderError, "tool result could not be encoded"), ErrorCode: tools.ErrorCodeProviderError}, nil
	}
	return tools.Result{
		Content:    content,
		Usage:      tools.Usage{Calls: 1},
		Billable:   true,
		HTTPStatus: status,
	}, nil
}

// decodeSearchResponse accepts an array root or the common envelope shapes.
func decodeSearchResponse(data []byte) ([]searchItem, string, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, "", errInvalidResponse
	}
	switch trimmed[0] {
	case '[':
		var items []searchItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, "", err
		}
		return items, "", nil
	case '{':
		var envelope searchEnvelope
		if err := json.Unmarshal(trimmed, &envelope); err != nil {
			return nil, "", err
		}
		switch {
		case len(envelope.Results) > 0:
			return envelope.Results, envelope.Answer, nil
		case len(envelope.Items) > 0:
			return envelope.Items, envelope.Answer, nil
		case len(envelope.Data) > 0:
			return envelope.Data, envelope.Answer, nil
		default:
			return nil, envelope.Answer, nil
		}
	default:
		return nil, "", errInvalidResponse
	}
}

var errInvalidResponse = &invalidResponseError{}

type invalidResponseError struct{}

func (*invalidResponseError) Error() string { return "deepseek: invalid search response" }

// compactSearchResults caps the total returned content. Titles and URLs are
// capped individually so a pathological result cannot dominate the prompt.
func compactSearchResults(items []searchItem, totalLimit int) []map[string]any {
	results := make([]map[string]any, 0, len(items))
	remaining := totalLimit
	for _, item := range items {
		compact := make(map[string]any, 4)
		if title := tools.TruncateText(strings.TrimSpace(item.title()), 2048); title != "" {
			compact["title"] = title
		}
		if url := tools.TruncateText(strings.TrimSpace(item.url()), 2048); url != "" {
			compact["url"] = url
		}
		content := strings.TrimSpace(item.content())
		if content != "" && remaining > 0 {
			budget := remaining
			if budget > searchItemLimit {
				budget = searchItemLimit
			}
			capped := tools.TruncateText(content, budget)
			compact["content"] = capped
			chars := utf8.RuneCountInString(capped)
			remaining -= chars
		}
		if item.PublishedAt != "" {
			compact["published_at"] = tools.TruncateText(item.PublishedAt, 128)
		}
		if len(compact) > 0 {
			results = append(results, compact)
		}
	}
	return results
}

// decodeInput decodes a tool call argument object. An empty argument string is
// treated as an empty object; a non-object argument is an error.
func decodeInput(raw json.RawMessage, out any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		return errInvalidArguments
	}
	return json.Unmarshal(trimmed, out)
}

var errInvalidArguments = &invalidArgumentsError{}

type invalidArgumentsError struct{}

func (*invalidArgumentsError) Error() string { return "deepseek: arguments must be a JSON object" }

// firstNonEmpty returns the first non-empty trimmed string.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
