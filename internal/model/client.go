package model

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
	"time"
)

type Provider interface {
	Complete(context.Context, string, []string, int) (Result, error)
}

type Usage struct {
	Input  int64 `json:"prompt_tokens"`
	Output int64 `json:"completion_tokens"`
}

type Result struct {
	Text  string
	Usage *Usage
}

type Client struct {
	endpoint string
	name     string
	key      string
	http     *http.Client
}

func New(baseURL, name, key string, timeout time.Duration) (*Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed == nil || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("model base URL must be an HTTP(S) URL without credentials, query or fragment")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("model name is required")
	}
	if timeout <= 0 {
		return nil, errors.New("request timeout must be positive")
	}
	return &Client{
		endpoint: strings.TrimRight(parsed.String(), "/") + "/chat/completions",
		name:     name,
		key:      key,
		http: &http.Client{
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (c *Client) Complete(ctx context.Context, instructions string, inputs []string, maxOutput int) (Result, error) {
	messages := make([]Message, 1, len(inputs)+1)
	messages[0] = Message{"system", instructions}
	for _, input := range inputs {
		messages = append(messages, Message{"user", input})
	}
	reply, err := c.Chat(ctx, ChatRequest{Messages: messages, MaxOutputTokens: maxOutput, JSON: true})
	result := Result{Usage: reply.Usage}
	if err != nil {
		return result, err
	}
	if reply.ChoiceCount != 1 || reply.FinishReason != "stop" {
		return result, errors.New("model response did not finish with one complete choice")
	}
	result.Text = reply.Text
	return result, nil
}

type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type Function struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ToolCall struct {
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type ChatRequest struct {
	Messages        []Message
	MaxOutputTokens int
	JSON            bool
	Tools           []Tool
	Temperature     *float64
	// UseCompletionLimit sends max_completion_tokens instead of max_tokens.
	UseCompletionLimit bool
	// Thinking opts the request into DeepSeek thinking mode.
	Thinking bool
}

type ChatResponse struct {
	Text         string
	ChoiceCount  int
	FinishReason string
	ToolCalls    []ToolCall
	Usage        *Usage
}

func (c *Client) Chat(ctx context.Context, input ChatRequest) (ChatResponse, error) {
	request := struct {
		Model               string            `json:"model"`
		Messages            []Message         `json:"messages"`
		MaxTokens           int               `json:"max_tokens,omitempty"`
		MaxCompletionTokens int               `json:"max_completion_tokens,omitempty"`
		ResponseFormat      map[string]string `json:"response_format,omitempty"`
		Temperature         *float64          `json:"temperature,omitempty"`
		Thinking            map[string]string `json:"thinking,omitempty"`
		Tools               []Tool            `json:"tools,omitempty"`
	}{
		Model: c.name, Messages: input.Messages, Tools: input.Tools, Temperature: input.Temperature,
	}
	endpoint, _ := url.Parse(c.endpoint)
	deepSeek := strings.EqualFold(endpoint.Hostname(), "api.deepseek.com")
	if input.UseCompletionLimit && !deepSeek {
		request.MaxCompletionTokens = input.MaxOutputTokens
	} else {
		request.MaxTokens = input.MaxOutputTokens
	}
	if input.JSON {
		request.ResponseFormat = map[string]string{"type": "json_object"}
	}
	if input.Thinking {
		request.Thinking = map[string]string{"type": "enabled"}
	} else if deepSeek {
		request.Thinking = map[string]string{"type": "disabled"}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return ChatResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return ChatResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	response, err := c.http.Do(req)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("model request: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ChatResponse{}, fmt.Errorf("model returned HTTP %d", response.StatusCode)
	}
	const maxResponse = 4 << 20
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("read model response: %w", err)
	}
	if len(payload) > maxResponse {
		return ChatResponse{}, errors.New("model response exceeds 4 MiB")
	}
	var reply struct {
		Choices []struct {
			Message struct {
				Content   string     `json:"content"`
				ToolCalls []ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *Usage `json:"usage"`
	}
	if err := json.Unmarshal(payload, &reply); err != nil {
		return ChatResponse{}, errors.New("invalid model response envelope")
	}
	result := ChatResponse{Usage: reply.Usage, ChoiceCount: len(reply.Choices)}
	if result.Usage != nil && (result.Usage.Input < 0 || result.Usage.Output < 0) {
		result.Usage = nil
	}
	if len(reply.Choices) == 1 {
		choice := reply.Choices[0]
		result.Text, result.ToolCalls, result.FinishReason = choice.Message.Content, choice.Message.ToolCalls, choice.FinishReason
	}
	return result, nil
}

func DecodeObject(text string, object any) error {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") && strings.HasSuffix(text, "```") {
		_, body, _ := strings.Cut(text, "\n")
		text = strings.TrimSpace(strings.TrimSuffix(body, "```"))
	}
	if !strings.HasPrefix(text, "{") {
		return errors.New("expected a JSON object")
	}
	return json.Unmarshal([]byte(text), object)
}
