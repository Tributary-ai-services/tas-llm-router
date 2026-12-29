package tokenvault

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
)

// Databunker is a Vault backed by Databunker's user-record API.
//
// Each token is one record whose `login` is "<tenant>.<token id>": Databunker
// indexes login, so the record is found by token id without a second store.
// The value sits under `value`, never under `email` or `phone`, which
// Databunker would index and require to be unique.
type Databunker struct {
	base   string
	apiKey string
	http   *http.Client

	mu     sync.Mutex
	stored map[string]struct{} // logins this process knows are in the vault
}

// maxRemembered bounds the in-process "already stored" set.
const maxRemembered = 50000

// NewDatabunker returns a vault client. timeout bounds each call; it sits on
// the request path the first time a value is seen.
func NewDatabunker(baseURL, apiKey string, timeout time.Duration) (*Databunker, error) {
	if strings.TrimSpace(baseURL) == "" || apiKey == "" {
		return nil, errors.New("tokenvault: databunker needs a URL and an API key")
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &Databunker{
		base:   strings.TrimRight(baseURL, "/"),
		apiKey: apiKey,
		http:   &http.Client{Timeout: timeout},
		stored: map[string]struct{}{},
	}, nil
}

func login(tenantID, tokenID string) string { return tenantID + "." + tokenID }

// Put stores the value. A token already in the vault is left as it is.
func (d *Databunker) Put(ctx context.Context, tenantID, tokenID, kind, value string) error {
	l := login(tenantID, tokenID)
	d.mu.Lock()
	_, known := d.stored[l]
	d.mu.Unlock()
	if known {
		return nil
	}
	if _, found, err := d.Get(ctx, tenantID, tokenID); err != nil {
		return err
	} else if !found {
		body, _ := json.Marshal(map[string]string{"login": l, "tenant_id": tenantID, "kind": kind, "value": value})
		status, _, err := d.do(ctx, http.MethodPost, "/v1/user", body)
		if err != nil {
			return err
		}
		if status >= 300 {
			// Another replica may have stored it between the read and the
			// write; only a record that is now there counts as success.
			if _, again, gerr := d.Get(ctx, tenantID, tokenID); gerr != nil || !again {
				return fmt.Errorf("tokenvault: store failed with status %d", status)
			}
		}
	}
	d.mu.Lock()
	if len(d.stored) >= maxRemembered {
		d.stored = map[string]struct{}{}
	}
	d.stored[l] = struct{}{}
	d.mu.Unlock()
	return nil
}

// Get returns the value stored under the token.
func (d *Databunker) Get(ctx context.Context, tenantID, tokenID string) (string, bool, error) {
	status, body, err := d.do(ctx, http.MethodGet, "/v1/user/login/"+url.PathEscape(login(tenantID, tokenID)), nil)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusNotFound {
		return "", false, nil
	}
	var resp struct {
		Status string                 `json:"status"`
		Data   map[string]interface{} `json:"data"`
	}
	if jerr := json.Unmarshal(body, &resp); jerr != nil {
		return "", false, fmt.Errorf("tokenvault: unreadable answer (status %d)", status)
	}
	if status >= 300 || resp.Status != "ok" {
		// Databunker answers a missing record with a non-ok status on some
		// versions rather than 404.
		if status < 500 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("tokenvault: lookup failed with status %d", status)
	}
	v, _ := resp.Data["value"].(string)
	if v == "" {
		return "", false, nil
	}
	return v, true, nil
}

// do never puts a request or response body in an error: both can hold the value.
func (d *Databunker) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.base+path, rd)
	if err != nil {
		return 0, nil, errors.New("tokenvault: could not build the request")
	}
	req.Header.Set("X-Bunker-Token", d.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, nil, errors.New("tokenvault: vault unreachable")
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, errors.New("tokenvault: could not read the answer")
	}
	return resp.StatusCode, out, nil
}
