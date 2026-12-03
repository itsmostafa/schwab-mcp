package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxBody caps response size so an oversized reply cannot exhaust memory.
const maxBody = 64 << 20

// Client calls the Schwab API with a bearer token from Auth.
type Client struct {
	BaseURL string
	Auth    *Auth
	HTTP    *http.Client
}

// retryDelay is the first backoff between retries; it doubles each attempt. Tests shorten it.
var retryDelay = 500 * time.Millisecond

const (
	maxRetries    = 2
	maxRetryAfter = 10 * time.Second
)

// do sends a request with an optional JSON body and returns the response body and headers.
// Non-2xx responses become errors carrying the status and Schwab's error body.
// Reads get one retry after a 401, with a reloaded or refreshed token, and retry 429/502/503/504.
// Order changes are never re-sent.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) ([]byte, http.Header, error) {
	// previewOrder is a POST but cannot change orders, so failures are safe to retry.
	// A DELETE or PUT to .../orders/previewOrder is an order ID, so the method must match too.
	mutation := method != http.MethodGet && !(method == http.MethodPost && strings.HasSuffix(path, "/previewOrder"))
	// Errors reach the model verbatim, so they must not carry the account hash.
	rp, hash := redactPath(path)
	// An empty ID would silently address a different endpoint, e.g. all accounts instead of one.
	for _, seg := range strings.Split(path, "/")[1:] {
		if seg == "" || seg == "." || seg == ".." {
			return nil, nil, fmt.Errorf("%s %s: empty or invalid ID in the request path", method, rp)
		}
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, nil, err
		}
	}
	u := c.BaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	reauthed := false
	for attempt := 0; ; attempt++ {
		token, err := c.Auth.Token(ctx)
		if err != nil {
			return nil, nil, err
		}
		data, h, status, err := c.send(ctx, method, u, token, payload, mutation, rp, hash)
		switch {
		case status == http.StatusUnauthorized && mutation:
			// A refresh can take seconds, so re-sending would skip checkOrder's quote check.
			c.Auth.reject(token)
			return nil, h, fmt.Errorf("%w; Schwab rejected the credentials, so the request was not executed; call this tool again", err)
		case status == http.StatusUnauthorized && !reauthed:
			reauthed = true
			c.Auth.reject(token)
			attempt--
			continue
		case status == http.StatusUnauthorized:
			c.Auth.reject(token)
			return nil, h, fmt.Errorf("%w; if this persists, call the login tool", err)
		case mutation || attempt >= maxRetries || !slices.Contains(retryStatuses, status):
			return data, h, err
		}
		wait := retryDelay << attempt
		if s, aerr := strconv.Atoi(h.Get("Retry-After")); aerr == nil && s > 0 {
			wait = min(time.Duration(s)*time.Second, maxRetryAfter)
		}
		select {
		case <-ctx.Done():
			return nil, h, err
		case <-time.After(wait):
		}
	}
}

// retryStatuses are rate-limit and gateway failures that usually clear within seconds.
var retryStatuses = []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}

// send makes one attempt. status is 0 when no response arrived.
func (c *Client) send(ctx context.Context, method, u, token string, payload []byte, mutation bool, rp, hash string) ([]byte, http.Header, int, error) {
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		// *url.Error repeats the full URL, hash and query included.
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err
		}
		if mutation {
			return nil, nil, 0, fmt.Errorf("%s %s: outcome unknown (%w); check get_orders before retrying", method, rp, err)
		}
		return nil, nil, 0, fmt.Errorf("%s %s: %w", method, rp, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err == nil && len(data) > maxBody {
		err = fmt.Errorf("response exceeds %d MB; narrow the request", maxBody>>20)
	}
	if err != nil {
		// 201 means Schwab accepted the order; callers only need its Location header.
		if mutation && resp.StatusCode == http.StatusCreated {
			return nil, resp.Header, resp.StatusCode, nil
		}
		err = fmt.Errorf("%s %s: HTTP %d: reading body: %w", method, rp, resp.StatusCode, err)
		if mutation {
			err = fmt.Errorf("%w; outcome unknown, check get_orders before retrying", err)
		}
		// Status 0: a broken body is not a clean rejection, so it gets no retry.
		return nil, resp.Header, 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		err := fmt.Errorf("%s %s: HTTP %d: %s", method, rp, resp.StatusCode, errorText(data, hash))
		if mutation && resp.StatusCode >= 500 {
			err = fmt.Errorf("%w; outcome unknown, check get_orders before retrying", err)
		}
		return nil, resp.Header, resp.StatusCode, err
	}
	return data, resp.Header, resp.StatusCode, nil
}

// redactPath replaces the account hash in a /trader/v1/accounts/{hash}/... path,
// and returns the hash so response bodies can be scrubbed of it too.
func redactPath(p string) (string, string) {
	const prefix = "/trader/v1/accounts/"
	rest, ok := strings.CutPrefix(p, prefix)
	if !ok || rest == "" || rest == "accountNumbers" {
		return p, ""
	}
	hash, tail, found := strings.Cut(rest, "/")
	if found {
		tail = "/" + tail
	}
	return prefix + "{accountHash}" + tail, hash
}

// errorText formats Schwab's {message, errors} body as "message: e1; e2", else returns it raw.
// Either form can quote the request, so the account hash is removed from the result.
func errorText(data []byte, hash string) string {
	var e struct {
		Message string   `json:"message"`
		Errors  []string `json:"errors"`
	}
	text := string(data)
	if json.Unmarshal(data, &e) == nil && e.Message != "" {
		text = e.Message
		if len(e.Errors) > 0 {
			text += ": " + strings.Join(e.Errors, "; ")
		}
	}
	if hash == "" {
		return text
	}
	return strings.ReplaceAll(text, hash, "{accountHash}")
}

// get sends a GET request and returns the response body.
func (c *Client) get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	b, _, err := c.do(ctx, http.MethodGet, path, q, nil)
	return b, err
}

// toQuery turns a tool input struct into query params using its json tags.
// Slices are comma-joined, null values dropped, and keys in skip (path params) omitted.
func toQuery(in any, skip ...string) url.Values {
	// Marshal/decode cannot fail for plain tool input structs.
	b, _ := json.Marshal(in)
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	_ = dec.Decode(&m)

	q := url.Values{}
	for k, v := range m {
		if v == nil || slices.Contains(skip, k) {
			continue
		}
		if list, ok := v.([]any); ok {
			parts := make([]string, len(list))
			for i, e := range list {
				parts[i] = fmt.Sprint(e)
			}
			q.Set(k, strings.Join(parts, ","))
			continue
		}
		q.Set(k, fmt.Sprint(v))
	}
	return q
}

// orderIDFromLocation returns the numeric order ID at the end of a Location header.
func orderIDFromLocation(h http.Header) (string, bool) {
	u, err := url.Parse(h.Get("Location"))
	if err != nil {
		return "", false
	}
	id := path.Base(u.Path)
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return "", false
	}
	return id, true
}
