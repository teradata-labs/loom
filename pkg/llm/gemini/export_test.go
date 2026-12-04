// Copyright 2026 Teradata

package gemini

import (
	"encoding/json"
	"net/http"
)

// NewClientForTest returns a client whose requests go to the test server at
// serverURL and not to the Gemini API. The external test package calls it to
// run the client under pkg/agent: an internal test cannot import pkg/agent,
// because pkg/agent imports this package.
func NewClientForTest(config Config, serverURL string) *Client {
	c := NewClient(config)
	c.httpClient.Transport = &mockTransport{baseURL: serverURL, original: http.DefaultTransport}
	return c
}

// FunctionPartsOnTheWire returns every functionCall and functionResponse
// object of a marshalled GenerateContentRequest, in order, as the raw JSON
// object the API receives. Tests call it to assert on the keys a request
// really carries, which the typed structs cannot show.
func FunctionPartsOnTheWire(request []byte) ([]map[string]interface{}, error) {
	var req struct {
		Contents []struct {
			Parts []map[string]json.RawMessage `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	var out []map[string]interface{}
	for _, c := range req.Contents {
		for _, part := range c.Parts {
			for _, key := range []string{"functionCall", "functionResponse"} {
				raw, ok := part[key]
				if !ok {
					continue
				}
				var obj map[string]interface{}
				if err := json.Unmarshal(raw, &obj); err != nil {
					return nil, err
				}
				out = append(out, obj)
			}
		}
	}
	return out, nil
}
