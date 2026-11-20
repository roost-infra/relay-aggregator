package acp

// The network seam for the preflight/external-summary lanes. Upstream uses
// undici's fetchWithTimeout + proxyDispatcher; this port keeps the same
// request/response contract behind HTTPDoer so fixtures can replay exact
// requests and canned responses without a socket, while DefaultHTTPDoer is a
// stdlib net/http implementation for real use.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPRequest is one preflight/summary egress request.
type HTTPRequest struct {
	Method         string
	URL            string
	Headers        map[string]string
	Body           string
	RedirectManual bool
	ProxyURL       string
	// MaxResponseBytes bounds the response read (0 = unbounded).
	MaxResponseBytes int
}

// HTTPResponse is the transport response. Body is fully read.
type HTTPResponse struct {
	Status  int
	Headers map[string]string
	Body    string
}

// HTTPDoer performs one HTTP request. Implementations must honor ctx
// cancellation and return a *TransportError for transport failures so
// ClassifyUpstreamFailure can reproduce the undici taxonomy.
type HTTPDoer interface {
	Do(ctx context.Context, request *HTTPRequest) (*HTTPResponse, error)
}

// DefaultHTTPDoer is the stdlib implementation.
var DefaultHTTPDoer HTTPDoer = netHTTPDoer{}

type netHTTPDoer struct{}

func (netHTTPDoer) Do(ctx context.Context, request *HTTPRequest) (*HTTPResponse, error) {
	parsed, err := url.Parse(request.URL)
	if err != nil {
		return nil, &TransportError{Message: "invalid URL", Name: "TypeError"}
	}
	var reader io.Reader
	if request.Body != "" {
		reader = strings.NewReader(request.Body)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, request.Method, parsed.String(), reader)
	if err != nil {
		return nil, &TransportError{Message: err.Error(), Name: "TypeError"}
	}
	for key, value := range request.Headers {
		httpRequest.Header.Set(key, value)
	}
	transport := &http.Transport{}
	if request.ProxyURL != "" {
		proxy, proxyErr := url.Parse(request.ProxyURL)
		if proxyErr == nil {
			transport.Proxy = http.ProxyURL(proxy)
		}
	}
	client := &http.Client{Transport: transport}
	if request.RedirectManual {
		client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		return nil, classifyNetHTTPError(err)
	}
	defer response.Body.Close()
	var body []byte
	if request.MaxResponseBytes > 0 {
		body, err = io.ReadAll(io.LimitReader(response.Body, int64(request.MaxResponseBytes)+1))
		if err == nil && len(body) > request.MaxResponseBytes {
			return nil, errors.New("External summary response exceeds its byte budget")
		}
	} else {
		body, err = io.ReadAll(response.Body)
	}
	if err != nil {
		return nil, classifyNetHTTPError(err)
	}
	headers := make(map[string]string, len(response.Header))
	for key, values := range response.Header {
		if len(values) > 0 {
			headers[strings.ToLower(key)] = values[0]
		}
	}
	return &HTTPResponse{Status: response.StatusCode, Headers: headers, Body: string(body)}, nil
}

func classifyNetHTTPError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &TransportError{Message: err.Error(), Name: "AbortError", Cause: err}
	}
	var timeout interface{ Timeout() bool }
	code := ""
	if errors.As(err, &timeout) && timeout.Timeout() {
		code = "UND_ERR_CONNECT_TIMEOUT"
	}
	return &TransportError{Message: err.Error(), Name: "TypeError", Code: code, Cause: err}
}

func parseURL(raw string) (*url.URL, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, false
	}
	return parsed, true
}

func nowEpochMS() int64 {
	return time.Now().UnixMilli()
}
