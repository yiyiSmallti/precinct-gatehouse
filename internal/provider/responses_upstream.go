package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

type callerKey struct{}

func WithCaller(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callerKey{}, id)
}

type wireMap = map[string]any

func responsesRequest(body []byte) ([]byte, error) {
	var req wireMap
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	var input []any
	messages, _ := req["messages"].([]any)
	for _, raw := range messages {
		m, _ := raw.(wireMap)
		role, _ := m["role"].(string)
		if role == "tool" {
			input = append(input, wireMap{"type": "function_call_output", "call_id": m["tool_call_id"], "output": m["content"]})
			continue
		}
		if role == "system" {
			role = "developer"
		}
		content := m["content"]
		if parts, ok := content.([]any); ok {
			for _, part := range parts {
				p, _ := part.(wireMap)
				switch p["type"] {
				case "text":
					p["type"] = "input_text"
					if role == "assistant" {
						p["type"] = "output_text"
					}
				case "image_url":
					img, _ := p["image_url"].(wireMap)
					p["type"] = "input_image"
					p["image_url"] = img["url"]
					if img["detail"] != nil {
						p["detail"] = img["detail"]
					}
				default:
					return nil, errors.New("unsupported ChatGPT content type")
				}
			}
		}
		if content != nil && content != "" {
			input = append(input, wireMap{"role": role, "content": content})
		}
		calls, _ := m["tool_calls"].([]any)
		for _, raw := range calls {
			call, _ := raw.(wireMap)
			fn, _ := call["function"].(wireMap)
			input = append(input, wireMap{"type": "function_call", "call_id": call["id"], "name": fn["name"], "arguments": fn["arguments"]})
		}
	}
	out := wireMap{"model": req["model"], "input": input, "store": false, "stream": true}
	if e := req["reasoning_effort"]; e != nil {
		out["reasoning"] = wireMap{"effort": e}
	}
	// Preserve the structured output contract requested by Codex reviews.
	if format, ok := req["response_format"].(wireMap); ok {
		switch format["type"] {
		case "json_schema":
			schema, _ := format["json_schema"].(wireMap)
			if schema == nil {
				return nil, errors.New("invalid structured response schema")
			}
			schema["type"] = "json_schema"
			out["text"] = wireMap{"format": schema}
		case "json_object":
			out["text"] = wireMap{"format": wireMap{"type": "json_object"}}
		}
	}
	if tools, ok := req["tools"].([]any); ok {
		for i, t := range tools {
			tool, _ := t.(wireMap)
			fn, _ := tool["function"].(wireMap)
			if fn == nil {
				return nil, errors.New("unsupported ChatGPT tool")
			}
			fn["type"] = "function"
			tools[i] = fn
		}
		out["tools"] = tools
	}
	if c := req["tool_choice"]; c != nil {
		if m, ok := c.(wireMap); ok {
			fn, _ := m["function"].(wireMap)
			c = wireMap{"type": "function", "name": fn["name"]}
		}
		out["tool_choice"] = c
	}
	return json.Marshal(out)
}

// External responses must pass through buffered redaction restoration before delivery.
func responsesReply(r *http.Response) (*http.Response, error) {
	defer r.Body.Close()
	sc := bufio.NewScanner(r.Body)
	sc.Buffer(nil, 32<<20)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		var event struct {
			Type     string
			Response struct {
				ID, Model string
				Created   float64 `json:"created_at"`
				Output    []struct {
					Type, Name, Arguments string
					CallID                string `json:"call_id"`
					Content               []struct{ Text, Refusal string }
				}
				Usage wireMap
			}
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type != "response.completed" {
			continue
		}
		res := event.Response
		var text strings.Builder
		var calls []any
		for _, item := range res.Output {
			for _, part := range item.Content {
				text.WriteString(part.Text)
				text.WriteString(part.Refusal)
			}
			if item.Type == "function_call" {
				calls = append(calls, wireMap{"id": item.CallID, "type": "function", "function": wireMap{"name": item.Name, "arguments": item.Arguments}})
			}
		}
		msg := wireMap{"role": "assistant", "content": text.String()}
		finish := "stop"
		if len(calls) > 0 {
			msg["tool_calls"] = calls
			finish = "tool_calls"
		} else if text.Len() == 0 {
			break
		}
		u := res.Usage
		data, err := json.Marshal(wireMap{"id": res.ID, "created": res.Created, "model": res.Model, "object": "chat.completion", "choices": []any{wireMap{"index": 0, "message": msg, "finish_reason": finish}}, "usage": wireMap{"prompt_tokens": u["input_tokens"], "completion_tokens": u["output_tokens"], "total_tokens": u["total_tokens"], "prompt_tokens_details": u["input_tokens_details"], "completion_tokens_details": u["output_tokens_details"]}})
		if err != nil {
			return nil, &UpstreamError{Err: err}
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		r.ContentLength = int64(len(data))
		r.Header = http.Header{"Content-Type": {"application/json"}}
		return r, nil
	}
	return nil, &UpstreamError{Status: 502, Err: errors.New("ChatGPT response did not complete")}
}
