// Package imagemcp exposes the running backend's image workspace as MCP tools.
// It is an HTTP client of /v1/image and holds no provider credentials: the
// endpoint and the image-only token come from the backend's discovery file.
package imagemcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/imagelink"
)

const maxJSONBytes = 8 << 20

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type client struct {
	root func() (string, error)
	http *http.Client
}

func newClient(root func() (string, error)) *client {
	// No proxy and no redirects: the token goes to the loopback backend only.
	transport := &http.Transport{Proxy: nil, ResponseHeaderTimeout: 2 * time.Minute, IdleConnTimeout: 30 * time.Second}
	return &client{root: root, http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// discover runs for every call, so a restarted LiveAgent (new port, new token)
// is picked up without reconfiguring the MCP client.
func (c *client) discover() (imagelink.Discovery, error) {
	root, err := c.root()
	if err != nil {
		return imagelink.Discovery{}, err
	}
	d, err := imagelink.Read(root)
	if errors.Is(err, imagelink.ErrNotRunning) {
		return d, errors.New("LiveAgent is not running: start LiveAgent and try again (if its data directory was moved, pass --data-dir to kn mcp serve)")
	}
	return d, err
}

func (c *client) send(ctx context.Context, d imagelink.Discovery, method, path string, body io.Reader, header map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(d.URL, "/")+"/v1/image/"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+d.ImageToken)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var dial *net.OpError
		if errors.As(err, &dial) && dial.Op == "dial" {
			return nil, errors.New("LiveAgent is not reachable: start LiveAgent and try again")
		}
		return nil, errors.New("the request to the image backend failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		return nil, backendError(resp)
	}
	return resp, nil
}

func backendError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var wire struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Reason  string `json:"reason"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Error.Code == "" {
		return fmt.Errorf("image backend returned HTTP %d", resp.StatusCode)
	}
	msg := wire.Error.Code + ": " + wire.Error.Message
	if wire.Error.Reason != "" {
		msg += " (" + wire.Error.Reason + ")"
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		msg += " — the backend was restarted; retry the call"
	case http.StatusForbidden:
		msg += " — this operation is not available to the image MCP token"
	}
	return errors.New(msg)
}

// json sends an optional JSON body and returns the response object's fields.
func (c *client) json(ctx context.Context, d imagelink.Discovery, method, path string, in any, header map[string]string) (map[string]json.RawMessage, error) {
	var body io.Reader
	h := map[string]string{"Accept": "application/json"}
	for k, v := range header {
		h[k] = v
	}
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
		h["Content-Type"] = "application/json"
	}
	resp, err := c.send(ctx, d, method, path, body, h)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes+1))
	if err != nil || len(raw) > maxJSONBytes {
		return nil, errors.New("image backend response could not be read")
	}
	out := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("image backend response is not a JSON object")
	}
	delete(out, "version")
	return out, nil
}
