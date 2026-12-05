package immich

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	bulkCheckBatchSize = 500
	albumAddBatchSize  = 500
)

// ClientOptions configures the Immich HTTP API client.
type ClientOptions struct {
	BaseURL    string
	APIKey     string
	Timeout    time.Duration
	Retries    int
	Insecure   bool
	HTTPClient *http.Client
}

// Client interacts with an Immich server's REST API.
type Client struct {
	baseURL          string
	apiKey           string
	retries          int
	httpClient       *http.Client
	useLegacyArchive atomic.Bool
}

// ServerVersion holds the version reported by GET /api/server/version.
type ServerVersion struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
	Patch int `json:"patch"`
}

func (v ServerVersion) String() string {
	return fmt.Sprintf("v%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// UserInfo holds basic details returned by GET /api/users/me.
type UserInfo struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// BulkCheckItem is a single entry for POST /api/assets/bulk-upload-check.
type BulkCheckItem struct {
	ID       string `json:"id"`
	Checksum string `json:"checksum"`
}

// BulkCheckResult is a single result from POST /api/assets/bulk-upload-check.
type BulkCheckResult struct {
	ID      string `json:"id"`
	AssetID string `json:"assetId"`
	Action  string `json:"action"` // "accept" or "reject"
	Reason  string `json:"reason"` // e.g. "duplicate", "unsupported-format"
}

// UploadAssetRequest carries metadata for POST /api/assets.
type UploadAssetRequest struct {
	DeviceAssetID    string
	DeviceID         string
	Filename         string
	ContentType      string
	ChecksumBase64   string
	FileCreatedAt    time.Time
	FileModifiedAt   time.Time
	IsFavorite       bool
	IsArchived       bool
	LivePhotoVideoID string
}

// UploadAssetResponse is returned by POST /api/assets.
type UploadAssetResponse struct {
	ID        string `json:"id"`
	Status    string `json:"status"`    // "created" or "duplicate"
	Duplicate bool   `json:"duplicate"` // legacy field on older Immich versions
}

// IsDuplicate reports whether Immich flagged the uploaded asset as an existing duplicate.
func (r UploadAssetResponse) IsDuplicate() bool {
	return r.Duplicate || strings.EqualFold(r.Status, "duplicate")
}

// UpdateAssetRequest carries mutable metadata fields for PUT /api/assets/{id}.
type UpdateAssetRequest struct {
	DateTimeOriginal *string  `json:"dateTimeOriginal,omitempty"`
	Description      *string  `json:"description,omitempty"`
	Latitude         *float64 `json:"latitude,omitempty"`
	Longitude        *float64 `json:"longitude,omitempty"`
	IsFavorite       *bool    `json:"isFavorite,omitempty"`
	IsArchived       *bool    `json:"-"` // translated to visibility="archive" or legacy isArchived
}

// Album represents an Immich album.
type Album struct {
	ID          string `json:"id"`
	AlbumName   string `json:"albumName"`
	Description string `json:"description"`
	AssetCount  int    `json:"assetCount"`
}

// Stack represents an Immich asset stack.
type Stack struct {
	ID             string `json:"id"`
	PrimaryAssetID string `json:"primaryAssetId"`
}

// APIError represents an HTTP error returned by Immich.
type APIError struct {
	StatusCode int
	Method     string
	Endpoint   string
	Body       string
}

func (e *APIError) Error() string {
	body := strings.TrimSpace(e.Body)
	if len(body) > 300 {
		body = body[:300] + "..."
	}
	if body == "" {
		return fmt.Sprintf("immich %s %s failed with status %d", e.Method, e.Endpoint, e.StatusCode)
	}
	return fmt.Sprintf("immich %s %s failed with status %d: %s", e.Method, e.Endpoint, e.StatusCode, body)
}

// NormalizeBaseURL normalizes an Immich server URL to end with "/api".
func NormalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("immich URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid immich URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid immich URL %q: scheme must be http or https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid immich URL %q: host is required", raw)
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(cleanPath, "/api") {
		cleanPath += "/api"
	}
	u.Path = cleanPath
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// NewClient constructs a configured Immich REST API client.
func NewClient(opts ClientOptions) (*Client, error) {
	baseURL, err := NormalizeBaseURL(opts.BaseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.APIKey) == "" {
		return nil, fmt.Errorf("immich API key is required")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	retries := opts.Retries
	if retries < 0 {
		retries = 0
	}

	hc := opts.HTTPClient
	if hc == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConnsPerHost = 32
		if opts.Insecure {
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
		}
		hc = &http.Client{
			Timeout:   timeout,
			Transport: transport,
		}
	}

	return &Client{
		baseURL:    baseURL,
		apiKey:     strings.TrimSpace(opts.APIKey),
		retries:    retries,
		httpClient: hc,
	}, nil
}

// Ping verifies basic connectivity to the Immich server.
func (c *Client) Ping(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodGet, "/server/ping", nil, nil)
}

// ServerVersion fetches the server version from Immich.
func (c *Client) ServerVersion(ctx context.Context) (ServerVersion, error) {
	var v ServerVersion
	err := c.doJSON(ctx, http.MethodGet, "/server/version", nil, &v)
	return v, err
}

// ValidateAuth verifies the API key and returns the authenticated user info.
func (c *Client) ValidateAuth(ctx context.Context) (UserInfo, error) {
	var u UserInfo
	err := c.doJSON(ctx, http.MethodGet, "/users/me", nil, &u)
	return u, err
}

// BulkUploadCheck checks which assets (by Base64 SHA-1 checksum) already exist on Immich.
func (c *Client) BulkUploadCheck(ctx context.Context, items []BulkCheckItem) (map[string]BulkCheckResult, error) {
	results := make(map[string]BulkCheckResult, len(items))
	for start := 0; start < len(items); start += bulkCheckBatchSize {
		end := start + bulkCheckBatchSize
		if end > len(items) {
			end = len(items)
		}
		payload := struct {
			Assets []BulkCheckItem `json:"assets"`
		}{Assets: items[start:end]}

		var resp struct {
			Results []BulkCheckResult `json:"results"`
		}
		if err := c.doJSON(ctx, http.MethodPost, "/assets/bulk-upload-check", payload, &resp); err != nil {
			return nil, err
		}
		for _, r := range resp.Results {
			results[r.ID] = r
		}
	}
	return results, nil
}

// UploadAsset uploads a single media asset using streaming multipart/form-data.
// openData is invoked per attempt (including retries) to obtain a fresh reader for the asset bytes.
func (c *Client) UploadAsset(ctx context.Context, req UploadAssetRequest, openData func() (io.ReadCloser, error)) (UploadAssetResponse, error) {
	useLegacy := c.useLegacyArchive.Load()

	var resp UploadAssetResponse
	err := c.withRetry(ctx, func() error {
		r, attemptErr := c.uploadAssetOnce(ctx, req, openData, useLegacy)
		if attemptErr != nil {
			// Fallback if an older Immich server rejects the newer "visibility" field with 400.
			var apiErr *APIError
			if req.IsArchived && !useLegacy && errors.As(attemptErr, &apiErr) && apiErr.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(apiErr.Body), "visibility") {
				c.useLegacyArchive.Store(true)
				useLegacy = true
				r2, err2 := c.uploadAssetOnce(ctx, req, openData, true)
				if err2 != nil {
					return err2
				}
				resp = r2
				return nil
			}
			return attemptErr
		}
		resp = r
		return nil
	})
	return resp, err
}

func (c *Client) uploadAssetOnce(ctx context.Context, req UploadAssetRequest, openData func() (io.ReadCloser, error), legacyArchive bool) (UploadAssetResponse, error) {
	dataRC, err := openData()
	if err != nil {
		return UploadAssetResponse{}, fmt.Errorf("open asset data for %q: %w", req.Filename, err)
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	go func() {
		defer dataRC.Close()
		writeErr := func() error {
			writeField := func(k, v string) error {
				if v == "" {
					return nil
				}
				return mw.WriteField(k, v)
			}
			if err := writeField("deviceAssetId", req.DeviceAssetID); err != nil {
				return err
			}
			if err := writeField("deviceId", req.DeviceID); err != nil {
				return err
			}
			if err := writeField("fileCreatedAt", req.FileCreatedAt.UTC().Format(time.RFC3339)); err != nil {
				return err
			}
			if err := writeField("fileModifiedAt", req.FileModifiedAt.UTC().Format(time.RFC3339)); err != nil {
				return err
			}
			if err := writeField("isFavorite", strconv.FormatBool(req.IsFavorite)); err != nil {
				return err
			}
			if req.IsArchived {
				if legacyArchive {
					if err := writeField("isArchived", "true"); err != nil {
						return err
					}
				} else {
					if err := writeField("visibility", "archive"); err != nil {
						return err
					}
				}
			}
			if req.LivePhotoVideoID != "" {
				if err := writeField("livePhotoVideoId", req.LivePhotoVideoID); err != nil {
					return err
				}
			}

			partHeader := make(textproto.MIMEHeader)
			partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="assetData"; filename=%q`, escapeQuotes(req.Filename)))
			ct := req.ContentType
			if ct == "" {
				ct = "application/octet-stream"
			}
			partHeader.Set("Content-Type", ct)

			part, err := mw.CreatePart(partHeader)
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, dataRC); err != nil {
				return err
			}
			return mw.Close()
		}()
		_ = pw.CloseWithError(writeErr)
	}()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/assets", pr)
	if err != nil {
		_ = pr.Close()
		return UploadAssetResponse{}, err
	}
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Content-Type", contentType)
	if req.ChecksumBase64 != "" {
		httpReq.Header.Set("x-immich-checksum", req.ChecksumBase64)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		_ = pr.Close()
		return UploadAssetResponse{}, err
	}
	defer httpResp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if err != nil {
		return UploadAssetResponse{}, err
	}

	if httpResp.StatusCode != http.StatusOK && httpResp.StatusCode != http.StatusCreated {
		return UploadAssetResponse{}, &APIError{
			StatusCode: httpResp.StatusCode,
			Method:     http.MethodPost,
			Endpoint:   "/assets",
			Body:       string(bodyBytes),
		}
	}

	var parsed UploadAssetResponse
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		return UploadAssetResponse{}, fmt.Errorf("parse upload response: %w (body: %s)", err, string(bodyBytes))
	}
	if parsed.ID == "" {
		return UploadAssetResponse{}, fmt.Errorf("upload response missing asset id (body: %s)", string(bodyBytes))
	}
	return parsed, nil
}

// UpdateAsset updates metadata fields on an existing Immich asset via PUT /api/assets/{id}.
func (c *Client) UpdateAsset(ctx context.Context, assetID string, req UpdateAssetRequest) error {
	buildBody := func(legacyArchive bool) map[string]any {
		body := make(map[string]any)
		if req.DateTimeOriginal != nil {
			body["dateTimeOriginal"] = *req.DateTimeOriginal
		}
		if req.Description != nil {
			body["description"] = *req.Description
		}
		if req.Latitude != nil && req.Longitude != nil {
			body["latitude"] = *req.Latitude
			body["longitude"] = *req.Longitude
		}
		if req.IsFavorite != nil {
			body["isFavorite"] = *req.IsFavorite
		}
		if req.IsArchived != nil && *req.IsArchived {
			if legacyArchive {
				body["isArchived"] = true
			} else {
				body["visibility"] = "archive"
			}
		}
		return body
	}

	useLegacy := c.useLegacyArchive.Load()
	body := buildBody(useLegacy)
	if len(body) == 0 {
		return nil
	}

	endpoint := "/assets/" + url.PathEscape(assetID)
	err := c.doJSON(ctx, http.MethodPut, endpoint, body, nil)
	if err != nil {
		var apiErr *APIError
		if req.IsArchived != nil && *req.IsArchived && !useLegacy && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(apiErr.Body), "visibility") {
			c.useLegacyArchive.Store(true)
			return c.doJSON(ctx, http.MethodPut, endpoint, buildBody(true), nil)
		}
	}
	return err
}

// ListAlbums fetches all albums belonging to the authenticated user.
func (c *Client) ListAlbums(ctx context.Context) ([]Album, error) {
	var albums []Album
	err := c.doJSON(ctx, http.MethodGet, "/albums", nil, &albums)
	return albums, err
}

// CreateAlbum creates a new album with an optional description and initial asset IDs.
func (c *Client) CreateAlbum(ctx context.Context, name, description string, assetIDs []string) (Album, error) {
	initial := assetIDs
	var remainder []string
	if len(initial) > albumAddBatchSize {
		remainder = initial[albumAddBatchSize:]
		initial = initial[:albumAddBatchSize]
	}

	payload := map[string]any{
		"albumName": name,
	}
	if description != "" {
		payload["description"] = description
	}
	if len(initial) > 0 {
		payload["assetIds"] = initial
	}

	var album Album
	if err := c.doJSON(ctx, http.MethodPost, "/albums", payload, &album); err != nil {
		return Album{}, err
	}

	if len(remainder) > 0 {
		if err := c.AddAssetsToAlbum(ctx, album.ID, remainder); err != nil {
			return album, err
		}
	}
	return album, nil
}

// AddAssetsToAlbum adds asset IDs to an existing album in safe batches.
func (c *Client) AddAssetsToAlbum(ctx context.Context, albumID string, assetIDs []string) error {
	if len(assetIDs) == 0 {
		return nil
	}
	endpoint := "/albums/" + url.PathEscape(albumID) + "/assets"
	for start := 0; start < len(assetIDs); start += albumAddBatchSize {
		end := start + albumAddBatchSize
		if end > len(assetIDs) {
			end = len(assetIDs)
		}
		payload := struct {
			IDs []string `json:"ids"`
		}{IDs: assetIDs[start:end]}
		if err := c.doJSON(ctx, http.MethodPut, endpoint, payload, nil); err != nil {
			return err
		}
	}
	return nil
}

// CreateStack groups assetIDs into an Immich stack where assetIDs[0] is the primary asset.
func (c *Client) CreateStack(ctx context.Context, assetIDs []string) (Stack, error) {
	if len(assetIDs) < 2 {
		return Stack{}, fmt.Errorf("stack requires at least 2 assets")
	}
	payload := struct {
		AssetIDs []string `json:"assetIds"`
	}{AssetIDs: assetIDs}
	var st Stack
	err := c.doJSON(ctx, http.MethodPost, "/stacks", payload, &st)
	return st, err
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, reqBody any, respOut any) error {
	var encoded []byte
	if reqBody != nil {
		var err error
		encoded, err = json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request for %s %s: %w", method, endpoint, err)
		}
	}

	return c.withRetry(ctx, func() error {
		var bodyReader io.Reader
		if encoded != nil {
			bodyReader = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+endpoint, bodyReader)
		if err != nil {
			return err
		}
		req.Header.Set("x-api-key", c.apiKey)
		req.Header.Set("Accept", "application/json")
		if encoded != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if err != nil {
			return err
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &APIError{
				StatusCode: resp.StatusCode,
				Method:     method,
				Endpoint:   endpoint,
				Body:       string(raw),
			}
		}

		if respOut != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, respOut); err != nil {
				return fmt.Errorf("decode response from %s %s: %w", method, endpoint, err)
			}
		}
		return nil
	})
}

func (c *Client) withRetry(ctx context.Context, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryable(err) || attempt == c.retries {
			return err
		}
		backoff := time.Duration(1<<attempt) * 500 * time.Millisecond
		if backoff > 10*time.Second {
			backoff = 10 * time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
	return lastErr
}

func isRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500
	}
	// Network / temporary transport errors are retryable.
	return true
}

func escapeQuotes(s string) string {
	return strings.NewReplacer("\\", "\\\\", `"`, `\"`).Replace(s)
}
