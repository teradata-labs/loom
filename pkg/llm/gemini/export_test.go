// Copyright 2026 Teradata

package gemini

import "net/http"

// NewClientForTest returns a client whose requests go to the test server at
// serverURL and not to the Gemini API. The external test package calls it to
// run the client under pkg/agent: an internal test cannot import pkg/agent,
// because pkg/agent imports this package.
func NewClientForTest(config Config, serverURL string) *Client {
	c := NewClient(config)
	c.httpClient.Transport = &mockTransport{baseURL: serverURL, original: http.DefaultTransport}
	return c
}
