// Package immich reads originals and metadata from the configured Immich API.
package immich

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thedavidweng/immich-amazon-sync/internal/bridge"
)

type Client struct {
	base            string
	baseURL         url.URL
	metadataURL     *url.URL
	headers         http.Header
	headersWithBody http.Header
	http            *http.Client
	mu              sync.Mutex
	version         string
}

func New(baseURL, apiKey string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return nil, &bridge.Error{Code: bridge.Protocol}
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return nil, &bridge.Error{Code: bridge.Protocol}
		}
	}
	if strings.TrimSpace(apiKey) == "" || strings.ContainsAny(apiKey, "\r\n") {
		return nil, &bridge.Error{Code: bridge.Authentication}
	}
	base := strings.TrimRight(u.String(), "/")
	if !strings.HasSuffix(base, "/api") {
		base += "/api"
	}
	normalized, err := url.Parse(base)
	if err != nil {
		return nil, &bridge.Error{Code: bridge.Protocol}
	}
	var transport http.RoundTripper
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		clone := base.Clone()
		clone.MaxIdleConnsPerHost = 16
		transport = clone
	}
	headers := http.Header{
		"X-Api-Key": []string{apiKey},
		"Accept":    []string{"application/json"},
	}
	headersWithBody := http.Header{
		"X-Api-Key":    []string{apiKey},
		"Accept":       []string{"application/json"},
		"Content-Type": []string{"application/json"},
	}
	metadataURL := *normalized
	metadataURL.Path += "/search/metadata"
	if metadataURL.RawPath != "" {
		metadataURL.RawPath += "/search/metadata"
	}
	return &Client{
		base: base, baseURL: *normalized, metadataURL: &metadataURL, headers: headers, headersWithBody: headersWithBody,
		http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func (c *Client) Identity(ctx context.Context) (string, error) {
	var user struct {
		ID string `json:"id"`
	}
	if err := c.json(ctx, http.MethodGet, "/users/me", nil, &user); err != nil {
		return "", err
	}
	if !isUUIDv4(user.ID) {
		return "", &bridge.Error{Code: bridge.Protocol}
	}
	identity := sha256.Sum256([]byte(c.base + "\x00" + strings.ToLower(user.ID)))
	return fmt.Sprintf("immich:%x", identity), nil
}

func (c *Client) Version(ctx context.Context) (string, error) {
	var v struct {
		Major *int `json:"major"`
		Minor *int `json:"minor"`
		Patch *int `json:"patch"`
	}
	if err := c.json(ctx, http.MethodGet, "/server/version", nil, &v); err != nil {
		return "", err
	}
	if v.Major == nil || v.Minor == nil || v.Patch == nil || *v.Major < 0 || *v.Minor < 0 || *v.Patch < 0 {
		return "", &bridge.Error{Code: bridge.Protocol}
	}
	return fmt.Sprintf("%d.%d.%d", *v.Major, *v.Minor, *v.Patch), nil
}

func (c *Client) cachedVersion(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != "" {
		return c.version, nil
	}
	version, err := c.Version(ctx)
	if err != nil {
		return "", err
	}
	c.version = version
	return version, nil
}

type byteBody struct {
	bytes.Reader
}

func (byteBody) Close() error { return nil }

func (c *Client) endpointURL(path string) *url.URL {
	if path == "/search/metadata" {
		return c.metadataURL
	}
	u := c.baseURL
	if i := strings.IndexByte(path, '?'); i >= 0 {
		u.Path += path[:i]
		u.RawQuery = path[i+1:]
		path = path[:i]
	} else {
		u.Path += path
	}
	if u.RawPath != "" {
		u.RawPath += path
	}
	return &u
}

func (c *Client) newRequest(ctx context.Context, method, path string, data []byte) *http.Request {
	u := c.endpointURL(path)
	headers := c.headers
	var body io.ReadCloser
	var length int64
	if data != nil {
		r := new(byteBody)
		r.Reset(data)
		body = r
		length = int64(len(data))
		headers = c.headersWithBody
	}
	req := http.Request{
		Method: method, URL: u, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: headers, Body: body, Host: u.Host, ContentLength: length,
	}
	if data != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			r := new(byteBody)
			r.Reset(data)
			return r, nil
		}
	}
	return req.WithContext(ctx)
}

func (c *Client) request(ctx context.Context, method, path string, payload any) (*http.Response, error) {
	return c.requestStatus(ctx, method, path, payload, http.StatusOK)
}

func encodePayload(payload any) ([]byte, error) {
	if payload == nil {
		return nil, nil
	}
	if search, ok := payload.(metadataSearchRequest); ok {
		return search.appendJSON(make([]byte, 0, 96)), nil
	}
	encoded, err := jsonv2.Marshal(payload)
	if err != nil {
		return nil, &bridge.Error{Code: bridge.Protocol}
	}
	return encoded, nil
}

func (c *Client) requestStatus(ctx context.Context, method, path string, payload any, allowed ...int) (*http.Response, error) {
	data, err := encodePayload(payload)
	if err != nil {
		return nil, err
	}
	return c.requestStatusData(ctx, method, path, data, allowed...)
}

// requestStatusData accepts only the listed success statuses. Every other
// response becomes a finite error; response bodies never reach callers or logs.
func (c *Client) requestStatusData(ctx context.Context, method, path string, data []byte, allowed ...int) (*http.Response, error) {
	resp, err := c.http.Do(c.newRequest(ctx, method, path, data))
	if err != nil {
		return nil, readError(ctx)
	}
	if !slices.Contains(allowed, resp.StatusCode) {
		_ = resp.Body.Close()
		code := bridge.Protocol
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			code = bridge.Authentication
		case http.StatusForbidden:
			code = bridge.Permission
		case http.StatusNotFound:
			code = bridge.NotFound
		case http.StatusConflict:
			code = bridge.Conflict
		case http.StatusTooManyRequests:
			code = bridge.RateLimit
		default:
			if resp.StatusCode >= 500 {
				code = bridge.Unavailable
			}
		}
		return nil, &bridge.Error{Code: code, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	return resp, nil
}

var (
	errDecode         = errors.New("response_decode")
	errInvalidVersion = errors.New("invalid_version")
)

func versionMajor(version string) (int, error) {
	major, rest, ok := strings.Cut(version, ".")
	if !ok || major == "" || rest == "" {
		return 0, errInvalidVersion
	}
	for i := 0; i < len(major); i++ {
		if major[i] < '0' || major[i] > '9' {
			return 0, errInvalidVersion
		}
	}
	number, err := strconv.Atoi(major)
	if err != nil {
		return 0, errInvalidVersion
	}
	return number, nil
}

func parseRetryAfter(header string) time.Duration {
	if seconds, err := strconv.ParseInt(header, 10, 32); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(0, time.Until(date))
	}
	return 0
}

func (c *Client) json(ctx context.Context, method, path string, payload, out any) error {
	return c.jsonStatus(ctx, method, path, payload, out, http.StatusOK)
}

func (c *Client) jsonStatus(ctx context.Context, method, path string, payload, out any, allowed ...int) error {
	data, err := encodePayload(payload)
	if err != nil {
		return err
	}
	return c.jsonStatusData(ctx, method, path, data, out, allowed...)
}

func (c *Client) jsonStatusData(ctx context.Context, method, path string, data []byte, out any, allowed ...int) error {
	metadataCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.requestStatusData(metadataCtx, method, path, data, allowed...)
	if err != nil {
		if ctx.Err() == nil && metadataCtx.Err() != nil {
			return &bridge.Error{Code: bridge.Unavailable}
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := jsonv2.UnmarshalRead(resp.Body, out,
		jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true), jsonv2.MatchCaseInsensitiveNames(true)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if metadataCtx.Err() != nil {
			return &bridge.Error{Code: bridge.Unavailable}
		}
		return fmt.Errorf("%w: %w", &bridge.Error{Code: bridge.Protocol}, errDecode)
	}
	return nil
}

const maxPooledMetadataBody = 4 << 20

var metadataBodyPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func readMetadataBody(resp *http.Response) ([]byte, *bytes.Buffer, error) {
	buf := metadataBodyPool.Get().(*bytes.Buffer)
	buf.Reset()
	if resp.ContentLength > 0 && resp.ContentLength <= maxPooledMetadataBody {
		buf.Grow(int(resp.ContentLength))
	}
	_, err := buf.ReadFrom(resp.Body)
	return buf.Bytes(), buf, err
}

func releaseMetadataBody(buf *bytes.Buffer) {
	if buf.Cap() <= maxPooledMetadataBody {
		buf.Reset()
		metadataBodyPool.Put(buf)
	}
}

func readError(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &bridge.Error{Code: bridge.Unavailable}
}
