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
	"net"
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
	defaultTimeout     = 5 * time.Minute
	maxJSONTimeout     = 2 * time.Minute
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
	timeout          time.Duration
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
	ID        string `json:"id"`
	AssetID   string `json:"assetId"`
	Action    string `json:"action"`    // "accept" or "reject"
	Reason    string `json:"reason"`    // e.g. "duplicate", "unsupported-format"
	IsTrashed bool   `json:"isTrashed"` // true if duplicate exists in Immich trash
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
	LivePhotoVideoID *string  `json:"livePhotoVideoId,omitempty"`
	IsArchived       *bool    `json:"-"` // translated to visibility="archive" or legacy isArchived
}

// Album represents an Immich album.
type Album struct {
	ID          string `json:"id"`
	AlbumName   string `json:"albumName"`
	Description string `json:"description"`
	OwnerID     string `json:"ownerId"`
	AssetCount  int    `json:"assetCount"`
}

// AlbumAssetResult represents a per-asset result from PUT /api/albums/{id}/assets.
type AlbumAssetResult struct {
	ID      string `json:"id"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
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

// RedirectError is returned when the Immich server responds with an HTTP redirect.
type RedirectError struct {
	StatusCode int
	Location   string
}

func (e *RedirectError) Error() string {
	return fmt.Sprintf("server redirected (%d) to %q; pass the final Immich URL directly via --url / IMMICH_URL", e.StatusCode, e.Location)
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
		timeout = defaultTimeout
	}
	retries := opts.Retries
	if retries < 0 {
		retries = 0
	}

	hc := opts.HTTPClient
	if hc == nil {
		dialer := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = dialer.DialContext
		transport.TLSHandshakeTimeout = 15 * time.Second
		// ResponseHeaderTimeout bounds waiting for Immich to respond AFTER the request body finishes,
		// without cutting off long-running large video uploads.
		transport.ResponseHeaderTimeout = timeout
		transport.MaxIdleConnsPerHost = 32
		if opts.Insecure {
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
		}
		hc = &http.Client{
			// Intentionally no total Client.Timeout so multi-GB video uploads on slow links are not killed mid-stream.
			Transport: transport,
			// Refuse redirects so custom headers like x-api-key are never forwarded to another host
			// and streaming POST /assets uploads do not break on 301/302/307/308.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				status := 0
				if req.Response != nil {
					status = req.Response.StatusCode
				}
				return &RedirectError{
					StatusCode: status,
					Location:   req.URL.String(),
				}
			},
		}
	}

	return &Client{
		baseURL:    baseURL,
		apiKey:     strings.TrimSpace(opts.APIKey),
		timeout:    timeout,
		retries:    retries,
		httpClient: hc,
	}, nil
}

// BaseURL returns the normalized Immich API base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// SetServerVersion configures version-specific API behavior (such as visibility vs legacy isArchived).
func (c *Client) SetServerVersion(v ServerVersion) {
	// Immich introduced AssetVisibility ("visibility": "archive") in v1.133.0.
	if v.Major > 0 && (v.Major < 1 || (v.Major == 1 && v.Minor < 133)) {
		c.useLegacyArchive.Store(true)
	} else if v.Major >= 1 {
		c.useLegacyArchive.Store(false)
	}
}

// Ping verifies basic connectivity to the Immich server.
func (c *Client) Ping(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodGet, "/server/ping", nil, nil, true)
}

// ServerVersion fetches the server version from Immich.
func (c *Client) ServerVersion(ctx context.Context) (ServerVersion, error) {
	var v ServerVersion
	err := c.doJSON(ctx, http.MethodGet, "/server/version", nil, &v, true)
	return v, err
}

// ValidateAuth verifies the API key and returns the authenticated user info.
func (c *Client) ValidateAuth(ctx context.Context) (UserInfo, error) {
	var u UserInfo
	err := c.doJSON(ctx, http.MethodGet, "/users/me", nil, &u, true)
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
		if err := c.doJSON(ctx, http.MethodPost, "/assets/bulk-upload-check", payload, &resp, true); err != nil {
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
			// Defense-in-depth fallback if an older Immich server rejects "visibility" with 400.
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

	// Watchdog aborts stalled body transfers if zero bytes make progress for c.timeout,
	// while permitting arbitrarily large videos to stream as long as bytes keep moving.
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	uploadDone := make(chan struct{})
	defer close(uploadDone)

	if c.timeout > 0 {
		go func() {
			checkEvery := c.timeout / 4
			if checkEvery < 50*time.Millisecond {
				checkEvery = 50 * time.Millisecond
			}
			if checkEvery > 5*time.Second {
				checkEvery = 5 * time.Second
			}
			ticker := time.NewTicker(checkEvery)
			defer ticker.Stop()
			for {
				select {
				case <-uploadDone:
					return
				case <-reqCtx.Done():
					return
				case now := <-ticker.C:
					if time.Duration(now.UnixNano()-lastProgress.Load()) > c.timeout {
						_ = pw.CloseWithError(errUploadIdleTimeout)
						cancelReq()
						return
					}
				}
			}
		}()
	}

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
			partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="assetData"; filename="%s"`, sanitizeMIMEFilename(req.Filename)))
			ct := req.ContentType
			if ct == "" {
				ct = "application/octet-stream"
			}
			partHeader.Set("Content-Type", ct)

			part, err := mw.CreatePart(partHeader)
			if err != nil {
				return err
			}
			tw := &progressWriter{dst: part, lastProgress: &lastProgress}
			if _, err := io.Copy(tw, dataRC); err != nil {
				return err
			}
			return mw.Close()
		}()
		_ = pw.CloseWithError(writeErr)
	}()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/assets", pr)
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

	if httpResp.StatusCode != http.StatusOK && httpResp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
		return UploadAssetResponse{}, &APIError{
			StatusCode: httpResp.StatusCode,
			Method:     http.MethodPost,
			Endpoint:   "/assets",
			Body:       string(bodyBytes),
		}
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if err != nil {
		return UploadAssetResponse{}, err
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
		if req.LivePhotoVideoID != nil {
			body["livePhotoVideoId"] = *req.LivePhotoVideoID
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
	err := c.doJSON(ctx, http.MethodPut, endpoint, body, nil, true)
	if err != nil {
		var apiErr *APIError
		if req.IsArchived != nil && *req.IsArchived && !useLegacy && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(apiErr.Body), "visibility") {
			c.useLegacyArchive.Store(true)
			return c.doJSON(ctx, http.MethodPut, endpoint, buildBody(true), nil, true)
		}
	}
	return err
}

// ListAlbums fetches all albums belonging to the authenticated user.
func (c *Client) ListAlbums(ctx context.Context) ([]Album, error) {
	var albums []Album
	err := c.doJSON(ctx, http.MethodGet, "/albums", nil, &albums, true)
	return albums, err
}

// CreateAlbum creates a new album with an optional description and initial asset IDs.
// POST /albums is not retried automatically to avoid creating duplicate albums on ambiguous errors.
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
	if err := c.doJSON(ctx, http.MethodPost, "/albums", payload, &album, false); err != nil {
		return Album{}, err
	}

	if len(remainder) > 0 {
		if err := c.AddAssetsToAlbum(ctx, album.ID, remainder); err != nil {
			return album, err
		}
	}
	return album, nil
}

// AddAssetsToAlbum adds asset IDs to an existing album in safe batches and checks per-asset results.
func (c *Client) AddAssetsToAlbum(ctx context.Context, albumID string, assetIDs []string) error {
	if len(assetIDs) == 0 {
		return nil
	}
	endpoint := "/albums/" + url.PathEscape(albumID) + "/assets"
	var itemErrs []string

	for start := 0; start < len(assetIDs); start += albumAddBatchSize {
		end := start + albumAddBatchSize
		if end > len(assetIDs) {
			end = len(assetIDs)
		}
		payload := struct {
			IDs []string `json:"ids"`
		}{IDs: assetIDs[start:end]}

		var results []AlbumAssetResult
		if err := c.doJSON(ctx, http.MethodPut, endpoint, payload, &results, true); err != nil {
			return err
		}
		for _, r := range results {
			if !r.Success && !strings.EqualFold(r.Error, "duplicate") {
				errMsg := r.Error
				if errMsg == "" {
					errMsg = "unknown error"
				}
				itemErrs = append(itemErrs, fmt.Sprintf("%s (%s)", r.ID, errMsg))
			}
		}
	}
	if len(itemErrs) > 0 {
		sample := itemErrs
		suffix := ""
		if len(sample) > 5 {
			suffix = fmt.Sprintf(" (+%d more)", len(sample)-5)
			sample = sample[:5]
		}
		return fmt.Errorf("failed to add %d asset(s) to album %s: %s%s", len(itemErrs), albumID, strings.Join(sample, ", "), suffix)
	}
	return nil
}

// CreateStack groups assetIDs into an Immich stack where assetIDs[0] is the primary asset.
// POST /stacks is not retried automatically to avoid duplicate stack mutations.
func (c *Client) CreateStack(ctx context.Context, assetIDs []string) (Stack, error) {
	if len(assetIDs) < 2 {
		return Stack{}, fmt.Errorf("stack requires at least 2 assets")
	}
	payload := struct {
		AssetIDs []string `json:"assetIds"`
	}{AssetIDs: assetIDs}
	var st Stack
	err := c.doJSON(ctx, http.MethodPost, "/stacks", payload, &st, false)
	return st, err
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, reqBody any, respOut any, retryable bool) error {
	var encoded []byte
	if reqBody != nil {
		var err error
		encoded, err = json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request for %s %s: %w", method, endpoint, err)
		}
	}

	jsonTimeout := c.timeout
	if jsonTimeout <= 0 || jsonTimeout > maxJSONTimeout {
		jsonTimeout = maxJSONTimeout
	}

	attempt := func() error {
		reqCtx, cancel := context.WithTimeout(ctx, jsonTimeout)
		defer cancel()

		var bodyReader io.Reader
		if encoded != nil {
			bodyReader = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, c.baseURL+endpoint, bodyReader)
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

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return &APIError{
				StatusCode: resp.StatusCode,
				Method:     method,
				Endpoint:   endpoint,
				Body:       string(raw),
			}
		}

		if respOut != nil {
			dec := json.NewDecoder(resp.Body)
			if err := dec.Decode(respOut); err != nil && !errors.Is(err, io.EOF) {
				return fmt.Errorf("decode response from %s %s: %w", method, endpoint, err)
			}
		} else {
			_, _ = io.Copy(io.Discard, resp.Body)
		}
		return nil
	}

	if !retryable {
		return attempt()
	}
	return c.withRetry(ctx, attempt)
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
		if !isRetryable(ctx, err) || attempt == c.retries {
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

func isRetryable(parentCtx context.Context, err error) bool {
	// Never retry if the caller's context was cancelled or expired.
	if parentCtx.Err() != nil {
		return false
	}
	// Never retry redirects (user needs to fix --url).
	var redirErr *RedirectError
	if errors.As(err, &redirErr) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500
	}
	// Network errors, idle timeouts, and per-attempt deadlines are retryable.
	return true
}

var errUploadIdleTimeout = errors.New("upload stalled: idle timeout exceeded")

type progressWriter struct {
	dst          io.Writer
	lastProgress *atomic.Int64
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 {
		w.lastProgress.Store(time.Now().UnixNano())
	}
	return n, err
}

// sanitizeMIMEFilename escapes quotes and backslashes and strips CR/LF for a Content-Disposition filename="...".
func sanitizeMIMEFilename(s string) string {
	return strings.NewReplacer("\\", "\\\\", `"`, `\"`, "\r", "", "\n", "").Replace(s)
}
