package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// authKey carries the server's *Auth in the request context to add, whose callers do not pass it.
type authKey struct{}

// errNoElicit means the client could not handle the URL elicitation, so callers fall back.
var errNoElicit = errors.New("URL elicitation failed")

// add registers a tool whose handler returns raw text (usually Schwab JSON).
// A returned error becomes a tool result with IsError set.
func add[In any](s *mcp.Server, t *mcp.Tool, fn func(ctx context.Context, in In) ([]byte, error)) {
	mcp.AddTool(s, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		b, err := withLogin(ctx, req, t.Name == "login", func() ([]byte, error) { return fn(ctx, in) })
		if err != nil {
			return nil, nil, err
		}
		if len(b) == 0 {
			b = []byte("OK")
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
	})
}

// withLogin runs fn. If the client supports URL elicitation and fn fails because the Schwab login
// is missing or expired, it asks the user to log in and runs fn once more after the login.
func withLogin(ctx context.Context, req *mcp.CallToolRequest, isLogin bool, fn func() ([]byte, error)) ([]byte, error) {
	a, _ := ctx.Value(authKey{}).(*Auth)
	caps := req.ClientCapabilities()
	// From 2026-07-28 the SDK refuses Elicit during a tool call, so those sessions keep today's flow.
	if a == nil || caps == nil || caps.Elicitation == nil || caps.Elicitation.URL == nil || req.ProtocolVersion() >= "2026-07-28" {
		return fn()
	}
	if isLogin {
		authURL, run, err := a.startLogin(false)
		if err != nil {
			return nil, err
		}
		// Re-running the login tool would start a second login, so report the status instead.
		if err := elicitLogin(ctx, req, authURL, run); !errors.Is(err, errNoElicit) {
			if err != nil {
				return nil, err
			}
			return []byte(a.Status()), nil
		}
		return fn()
	}
	b, err := fn()
	// Only errNotLoggedIn may re-run fn: Auth.Token returns it before a request is sent, or after
	// Schwab answered 401 and so did not act, which keeps order changes from running twice.
	if !errors.Is(err, errNotLoggedIn) {
		return b, err
	}
	authURL, run, lerr := a.startLogin(false)
	if lerr != nil {
		return nil, fmt.Errorf("%w (the login could not start: %v)", err, lerr)
	}
	switch lerr := elicitLogin(ctx, req, authURL, run); {
	case errors.Is(lerr, errNoElicit):
		return b, err
	case lerr != nil:
		return nil, lerr
	}
	return fn()
}

// elicitLogin asks the client to open the login URL and waits for the login to finish.
// It returns errNoElicit if the elicitation request fails.
func elicitLogin(ctx context.Context, req *mcp.CallToolRequest, authURL string, run *loginRun) error {
	// A client may show the prompt and never answer; the login itself gives up after loginTimeout.
	ectx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	res, err := req.Session.Elicit(ectx, &mcp.ElicitParams{
		Mode: "url",
		Message: "Log in to Schwab to continue. Approve access in the browser, " +
			"and accept the self-signed certificate warning on the redirect back to this computer.",
		URL:           authURL,
		ElicitationID: rand.Text(),
	})
	if err != nil && ctx.Err() == nil && errors.Is(ectx.Err(), context.DeadlineExceeded) {
		// The user was shown the prompt, so falling back silently would hide why nothing ran.
		return errors.New("the Schwab login did not complete (no answer within " + loginTimeout.String() + "); call login to try again")
	}
	if err != nil {
		return errNoElicit
	}
	switch res.Action {
	case "accept":
	case "decline":
		return errors.New("the user declined the Schwab login, so nothing was run; call login to try again")
	case "cancel":
		return errors.New("the user canceled the Schwab login, so nothing was run; call login to try again")
	default:
		return errNoElicit
	}
	if err := run.wait(ctx); err != nil {
		return errors.New("the Schwab login did not complete (" + err.Error() + "); call login to try again")
	}
	return nil
}

// readOnly marks a tool that does not change anything.
func readOnly() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true}
}

// destructive marks a tool that changes live orders.
func destructive() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{DestructiveHint: new(true)}
}

func registerTools(s *mcp.Server, c *Client, cfg Config) {
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			return next(context.WithValue(ctx, authKey{}, c.Auth), method, req)
		}
	})
	add(s, &mcp.Tool{
		Name: "login",
		Description: "Start Schwab OAuth login or re-login. Returns a URL the user must open in a browser to approve access. " +
			"Use when a tool reports not logged in, or at any time to renew the 7-day Schwab login before it expires. " +
			"Call auth_status afterwards to confirm it completed.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, func(ctx context.Context, _ struct{}) ([]byte, error) {
		authURL, err := c.Auth.StartLogin()
		if err != nil {
			return nil, err
		}
		return []byte("Open this URL in a browser and approve access (accept the self-signed certificate warning " +
			"on the redirect), then retry the previous request:\n" + authURL), nil
	})
	add(s, &mcp.Tool{
		Name:        "auth_status",
		Description: "Show whether the server is logged in to Schwab, when the 7-day login expires, and whether a login is waiting for approval.",
		Annotations: readOnly(),
	}, func(context.Context, struct{}) ([]byte, error) {
		return []byte(c.Auth.Status()), nil
	})
	registerAccountTools(s, c, cfg)
	registerMarketTools(s, c)
}
