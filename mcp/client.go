package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// Client is an HTTP client for the Taskwondo REST API, bound to one tool call.
type Client struct {
	ctx        context.Context
	baseURL    string
	tokens     tokenSource
	namespace  string // active namespace slug (empty = default)
	httpClient *http.Client
}

// NewClient creates a client with a fixed bearer, such as an API key.
func NewClient(baseURL, apiKey, namespace string) *Client {
	return newClientWithSource(context.Background(), baseURL, staticToken{value: secret(apiKey)}, namespace)
}

// newClientWithSource creates a client that asks tokens for its bearer on every
// request and sends every request under ctx.
func newClientWithSource(ctx context.Context, baseURL string, tokens tokenSource, namespace string) *Client {
	return &Client{
		ctx:       ctx,
		baseURL:   strings.TrimRight(baseURL, "/"),
		tokens:    tokens,
		namespace: namespace,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// Namespace is the API response for a namespace.
type Namespace struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	IsDefault   bool   `json:"is_default"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// --- Response types ---

type apiResponse struct {
	Data json.RawMessage `json:"data"`
	Meta *listMeta       `json:"meta,omitempty"`
}

type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type listMeta struct {
	Cursor  *string `json:"cursor"`
	HasMore bool    `json:"has_more"`
	Total   int     `json:"total"`
}

type User struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	GlobalRole  string `json:"global_role"`
	// OAuthClient is set by /auth/me for an OAuth principal: the app the user
	// consented to.
	OAuthClient *OAuthClientInfo `json:"oauth_client,omitempty"`
}

// OAuthClientInfo names the OAuth client behind a token.
type OAuthClientInfo struct {
	ClientID   string `json:"client_id"`
	ClientName string `json:"client_name"`
}

type Project struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Key               string  `json:"key"`
	Description       *string `json:"description,omitempty"`
	DefaultWorkflowID *string `json:"default_workflow_id,omitempty"`
	ItemCounter       int     `json:"item_counter"`
	MemberCount       int     `json:"member_count,omitempty"`
	OpenCount         int     `json:"open_count,omitempty"`
	InProgressCount   int     `json:"in_progress_count,omitempty"`
	CreatedAt         string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
}

type WorkItem struct {
	ID          string   `json:"id"`
	ProjectKey  string   `json:"project_key"`
	ItemNumber  int      `json:"item_number"`
	DisplayID   string   `json:"display_id"`
	URL         string   `json:"url,omitempty"`
	Type        string   `json:"type"`
	Title       string   `json:"title"`
	Description *string  `json:"description,omitempty"`
	Status      string   `json:"status"`
	Priority    string   `json:"priority"`
	AssigneeID  *string  `json:"assignee_id,omitempty"`
	ReporterID  string   `json:"reporter_id"`
	QueueID     *string  `json:"queue_id,omitempty"`
	MilestoneID *string  `json:"milestone_id,omitempty"`
	Visibility  string   `json:"visibility"`
	Labels      []string `json:"labels"`
	Complexity  *int     `json:"complexity,omitempty"`
	DueDate     *string  `json:"due_date,omitempty"`
	ResolvedAt  *string  `json:"resolved_at,omitempty"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

type WorkItemList struct {
	Items   []WorkItem `json:"items"`
	Cursor  *string    `json:"cursor"`
	HasMore bool       `json:"has_more"`
	Total   int        `json:"total"`
}

type Comment struct {
	ID         string  `json:"id"`
	AuthorID   *string `json:"author_id,omitempty"`
	Body       string  `json:"body"`
	Visibility string  `json:"visibility"`
	EditCount  int     `json:"edit_count"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
}

type WorkflowStatus struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	DisplayName string  `json:"display_name"`
	Category    string  `json:"category"`
	Position    int     `json:"position"`
	Color       *string `json:"color,omitempty"`
}

// SearchResult represents a single result from the /api/v1/search endpoint.
type SearchResult struct {
	EntityType    string  `json:"entity_type"`
	EntityID      string  `json:"entity_id"`
	ProjectKey    string  `json:"project_key,omitempty"`
	ItemNumber    *int    `json:"item_number,omitempty"`
	NamespaceSlug string  `json:"namespace_slug,omitempty"`
	ResourcePath  string  `json:"resource_path,omitempty"`
	Score         float64 `json:"score"`
	Content       string  `json:"snippet"`
}

// nsPrefix returns the namespace path prefix for project-scoped API routes.
func (c *Client) nsPrefix() string {
	if c.namespace != "" && c.namespace != "default" {
		return "/" + c.namespace
	}
	return "/default"
}

// --- API methods ---

func (c *Client) doRequest(method, path string, body interface{}) ([]byte, error) {
	var payload []byte
	contentType := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request: %w", err)
		}
		payload = data
		contentType = "application/json"
	}
	resp, err := c.send(c.httpClient, method, path, payload, contentType)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, c.transportError("read response", err)
	}
	if resp.StatusCode >= 400 {
		return nil, apiErrorFromBody(resp.StatusCode, respBody)
	}
	return respBody, nil
}

// errAPIUnreachable is serve mode's tool error for a failed API request.
var errAPIUnreachable = errors.New("Taskwondo is not reachable right now; try again")

// transportError describes a request that failed below HTTP. In serve mode
// the API URL is the deployment's internal one (http://api:8080) and a
// transport error names it, and the addresses behind it, so the user gets a
// generic message and the detail goes to the server log. In stdio mode the
// URL is the user's own and the detail helps them.
func (c *Client) transportError(op string, err error) error {
	if _, internal := c.tokens.(*exchangedTokenSource); internal {
		zerolog.Ctx(c.ctx).Error().Err(err).Msg("API " + op + " failed")
		return errAPIUnreachable
	}
	return fmt.Errorf("%s: %w", op, err)
}

// send performs one API request with the current bearer. When the API answers
// 401 and the token source can renew its credential, the request is sent once
// more, body included, with the fresh bearer. The caller closes the body.
func (c *Client) send(httpClient *http.Client, method, path string, payload []byte, contentType string) (*http.Response, error) {
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; ; attempt++ {
		token, err := c.tokens.Token(ctx)
		if err != nil {
			return nil, err
		}
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", userAgent())
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, c.transportError("request failed", err)
		}
		if resp.StatusCode != http.StatusUnauthorized {
			return resp, nil
		}
		if attempt > 0 {
			if obs, ok := c.tokens.(retryRefusalObserver); ok {
				obs.RetryRefused(ctx)
			}
			return resp, nil
		}
		renewErr := c.tokens.Unauthorized(ctx, token)
		if renewErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			continue
		}
		if errors.Is(renewErr, errNoRetry) {
			return resp, nil
		}
		resp.Body.Close()
		return nil, renewErr
	}
}

// apiErrorFromBody turns an API error response into an error that names the
// API's message when there is one.
func apiErrorFromBody(status int, body []byte) error {
	var apiErr apiError
	if json.Unmarshal(body, &apiErr) == nil && apiErr.Error.Message != "" {
		return fmt.Errorf("%s (HTTP %d)", apiErr.Error.Message, status)
	}
	return fmt.Errorf("HTTP %d: %s", status, truncateForError(body))
}

func truncateForError(body []byte) string {
	const max = 512
	if len(body) > max {
		return string(body[:max]) + "…"
	}
	return string(body)
}

func (c *Client) GetMe() (*User, error) {
	data, err := c.doRequest("GET", "/api/v1/auth/me", nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var user User
	if err := json.Unmarshal(resp.Data, &user); err != nil {
		return nil, fmt.Errorf("decode user: %w", err)
	}
	return &user, nil
}

func (c *Client) ListNamespaces() ([]Namespace, error) {
	data, err := c.doRequest("GET", "/api/v1/namespaces", nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var namespaces []Namespace
	if err := json.Unmarshal(resp.Data, &namespaces); err != nil {
		return nil, fmt.Errorf("decode namespaces: %w", err)
	}
	return namespaces, nil
}

// Search performs a cross-project search via /api/v1/search (namespace-agnostic).
func (c *Client) Search(query, entityType string, limit int) ([]SearchResult, error) {
	q := url.Values{}
	q.Set("q", query)
	if entityType != "" {
		q.Set("entity_type", entityType)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	data, err := c.doRequest("GET", "/api/v1/search?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data struct {
			FTS struct {
				Results []SearchResult `json:"results"`
			} `json:"fts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode search response: %w", err)
	}
	return resp.Data.FTS.Results, nil
}

func (c *Client) ListProjects() ([]Project, error) {
	data, err := c.doRequest("GET", "/api/v1"+c.nsPrefix()+"/projects", nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var projects []Project
	if err := json.Unmarshal(resp.Data, &projects); err != nil {
		return nil, fmt.Errorf("decode projects: %w", err)
	}
	return projects, nil
}

func (c *Client) GetProject(key string) (*Project, error) {
	data, err := c.doRequest("GET", "/api/v1"+c.nsPrefix()+"/projects/"+url.PathEscape(key), nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var project Project
	if err := json.Unmarshal(resp.Data, &project); err != nil {
		return nil, fmt.Errorf("decode project: %w", err)
	}
	return &project, nil
}

type ListWorkItemsParams struct {
	Project    string
	Statuses   []string
	Priorities []string
	Types      []string
	Assignee   string
	Milestones []string
	Search     string
	Limit      int
}

func (c *Client) ListWorkItems(params ListWorkItemsParams) (*WorkItemList, error) {
	q := url.Values{}
	if params.Search != "" {
		q.Set("q", params.Search)
	}
	if len(params.Statuses) > 0 {
		q.Set("status", strings.Join(params.Statuses, ","))
	}
	if len(params.Priorities) > 0 {
		q.Set("priority", strings.Join(params.Priorities, ","))
	}
	if len(params.Types) > 0 {
		q.Set("type", strings.Join(params.Types, ","))
	}
	if params.Assignee != "" {
		q.Set("assignees", params.Assignee)
	}
	if len(params.Milestones) > 0 {
		q.Set("milestones", strings.Join(params.Milestones, ","))
	}
	if params.Limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", params.Limit))
	}

	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items", url.PathEscape(params.Project))
	if len(q) > 0 {
		path += "?" + q.Encode()
	}

	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}

	// The list endpoint returns {data: [...], meta: {...}}
	var raw struct {
		Data []WorkItem `json:"data"`
		Meta listMeta   `json:"meta"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode work items: %w", err)
	}

	return &WorkItemList{
		Items:   raw.Data,
		Cursor:  raw.Meta.Cursor,
		HasMore: raw.Meta.HasMore,
		Total:   raw.Meta.Total,
	}, nil
}

func (c *Client) GetWorkItem(projectKey string, itemNumber int) (*WorkItem, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var item WorkItem
	if err := json.Unmarshal(resp.Data, &item); err != nil {
		return nil, fmt.Errorf("decode work item: %w", err)
	}
	return &item, nil
}

type CreateWorkItemParams struct {
	Project     string   `json:"-"`
	Title       string   `json:"title"`
	Type        string   `json:"type,omitempty"`
	Priority    string   `json:"priority,omitempty"`
	Description *string  `json:"description,omitempty"`
	AssigneeID  *string  `json:"assignee_id,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	DueDate     *string  `json:"due_date,omitempty"`
}

func (c *Client) CreateWorkItem(params CreateWorkItemParams) (*WorkItem, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items", url.PathEscape(params.Project))
	data, err := c.doRequest("POST", path, params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var item WorkItem
	if err := json.Unmarshal(resp.Data, &item); err != nil {
		return nil, fmt.Errorf("decode work item: %w", err)
	}
	return &item, nil
}

func (c *Client) UpdateWorkItem(projectKey string, itemNumber int, updates map[string]interface{}) (*WorkItem, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("PATCH", path, updates)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var item WorkItem
	if err := json.Unmarshal(resp.Data, &item); err != nil {
		return nil, fmt.Errorf("decode work item: %w", err)
	}
	return &item, nil
}

func (c *Client) ListComments(projectKey string, itemNumber int) ([]Comment, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/comments", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var comments []Comment
	if err := json.Unmarshal(resp.Data, &comments); err != nil {
		return nil, fmt.Errorf("decode comments: %w", err)
	}
	return comments, nil
}

type CreateCommentParams struct {
	Body       string `json:"body"`
	Visibility string `json:"visibility,omitempty"`
}

func (c *Client) CreateComment(projectKey string, itemNumber int, params CreateCommentParams) (*Comment, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/comments", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("POST", path, params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var comment Comment
	if err := json.Unmarshal(resp.Data, &comment); err != nil {
		return nil, fmt.Errorf("decode comment: %w", err)
	}
	return &comment, nil
}

type Attachment struct {
	ID          string `json:"id"`
	UploaderID  string `json:"uploader_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	Comment     string `json:"comment"`
	DownloadURL string `json:"download_url"`
	CreatedAt   string `json:"created_at"`
}

// UploadAttachment uploads content as filename to a work item. contentType is
// optional; without it the part is sent as application/octet-stream.
func (c *Client) UploadAttachment(projectKey string, itemNumber int, filename string, content []byte, contentType, comment string) (*Attachment, error) {
	var body bytes.Buffer
	// Room for the content and the part headers, so the buffer is filled
	// once instead of regrown (and copied) as the file is written.
	body.Grow(len(content) + len(filename) + len(comment) + 1024)
	writer := multipart.NewWriter(&body)

	var part io.Writer
	var err error
	if contentType == "" {
		part, err = writer.CreateFormFile("file", filename)
	} else {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": filename}))
		h.Set("Content-Type", contentType)
		part, err = writer.CreatePart(h)
	}
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}
	if _, err := part.Write(content); err != nil {
		return nil, fmt.Errorf("copy file: %w", err)
	}
	if comment != "" {
		if err := writer.WriteField("comment", comment); err != nil {
			return nil, fmt.Errorf("write comment field: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/attachments", url.PathEscape(projectKey), itemNumber)
	// Use a longer timeout for file uploads
	uploadClient := &http.Client{Timeout: 2 * time.Minute}
	resp, err := c.send(uploadClient, "POST", path, body.Bytes(), writer.FormDataContentType())
	if err != nil {
		return nil, fmt.Errorf("upload failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, c.transportError("read response", err)
	}
	if resp.StatusCode >= 400 {
		return nil, apiErrorFromBody(resp.StatusCode, respBody)
	}

	var apiResp apiResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var attachment Attachment
	if err := json.Unmarshal(apiResp.Data, &attachment); err != nil {
		return nil, fmt.Errorf("decode attachment: %w", err)
	}
	return &attachment, nil
}

// UploadAttachmentFile uploads a local file (stdio mode only).
func (c *Client) UploadAttachmentFile(projectKey string, itemNumber int, filePath, comment string) (*Attachment, error) {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("open file: %w", err)
	}
	return c.UploadAttachment(projectKey, itemNumber, filepath.Base(filePath), content, "", comment)
}

type Event struct {
	ID        string                 `json:"id"`
	EventType string                 `json:"event_type"`
	Actor     *EventActor            `json:"actor,omitempty"`
	FieldName *string                `json:"field_name,omitempty"`
	OldValue  *string                `json:"old_value,omitempty"`
	NewValue  *string                `json:"new_value,omitempty"`
	Metadata  map[string]interface{} `json:"metadata"`
	CreatedAt string                 `json:"created_at"`
}

type EventActor struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type Relation struct {
	ID              string `json:"id"`
	SourceDisplayID string `json:"source_display_id"`
	SourceTitle     string `json:"source_title"`
	TargetDisplayID string `json:"target_display_id"`
	TargetTitle     string `json:"target_title"`
	RelationType    string `json:"relation_type"`
	CreatedBy       string `json:"created_by"`
	CreatedAt       string `json:"created_at"`
}

func (c *Client) ListEvents(projectKey string, itemNumber int) ([]Event, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/events", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var events []Event
	if err := json.Unmarshal(resp.Data, &events); err != nil {
		return nil, fmt.Errorf("decode events: %w", err)
	}
	return events, nil
}

func (c *Client) CreateRelation(projectKey string, itemNumber int, targetDisplayID, relationType string) (*Relation, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/relations", url.PathEscape(projectKey), itemNumber)
	params := map[string]string{
		"target_display_id": targetDisplayID,
		"relation_type":     relationType,
	}
	data, err := c.doRequest("POST", path, params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var relation Relation
	if err := json.Unmarshal(resp.Data, &relation); err != nil {
		return nil, fmt.Errorf("decode relation: %w", err)
	}
	return &relation, nil
}

func (c *Client) ListRelations(projectKey string, itemNumber int) ([]Relation, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/relations", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var relations []Relation
	if err := json.Unmarshal(resp.Data, &relations); err != nil {
		return nil, fmt.Errorf("decode relations: %w", err)
	}
	return relations, nil
}

func (c *Client) ListAttachments(projectKey string, itemNumber int) ([]Attachment, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/attachments", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var attachments []Attachment
	if err := json.Unmarshal(resp.Data, &attachments); err != nil {
		return nil, fmt.Errorf("decode attachments: %w", err)
	}
	return attachments, nil
}

type TimeEntry struct {
	ID              string  `json:"id"`
	UserID          string  `json:"user_id"`
	StartedAt       string  `json:"started_at"`
	DurationSeconds int     `json:"duration_seconds"`
	Description     *string `json:"description,omitempty"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

type TimeEntryList struct {
	Entries            []TimeEntry `json:"entries"`
	TotalLoggedSeconds int         `json:"total_logged_seconds"`
}

type CreateTimeEntryParams struct {
	StartedAt       string `json:"started_at"`
	DurationSeconds int    `json:"duration_seconds"`
	Description     string `json:"description,omitempty"`
}

func (c *Client) CreateTimeEntry(projectKey string, itemNumber int, params CreateTimeEntryParams) (*TimeEntry, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/time-entries", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("POST", path, params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var entry TimeEntry
	if err := json.Unmarshal(resp.Data, &entry); err != nil {
		return nil, fmt.Errorf("decode time entry: %w", err)
	}
	return &entry, nil
}

func (c *Client) ListTimeEntries(projectKey string, itemNumber int) (*TimeEntryList, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/time-entries", url.PathEscape(projectKey), itemNumber)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	// The API returns {data: {entries: [...], total_logged_seconds: N}}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var list TimeEntryList
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		return nil, fmt.Errorf("decode time entries: %w", err)
	}
	return &list, nil
}

func (c *Client) UpdateTimeEntry(projectKey string, itemNumber int, entryID string, updates map[string]interface{}) (*TimeEntry, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/time-entries/%s", url.PathEscape(projectKey), itemNumber, url.PathEscape(entryID))
	data, err := c.doRequest("PATCH", path, updates)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var entry TimeEntry
	if err := json.Unmarshal(resp.Data, &entry); err != nil {
		return nil, fmt.Errorf("decode time entry: %w", err)
	}
	return &entry, nil
}

func (c *Client) DeleteTimeEntry(projectKey string, itemNumber int, entryID string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/time-entries/%s", url.PathEscape(projectKey), itemNumber, url.PathEscape(entryID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- New types ---

type ProjectMember struct {
	UserID      string `json:"user_id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	CreatedAt   string `json:"created_at"`
}

type Milestone struct {
	ID          string  `json:"id"`
	ProjectID   string  `json:"project_id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	DueDate     *string `json:"due_date,omitempty"`
	Status      string  `json:"status"`
	OpenCount   int     `json:"open_count"`
	ClosedCount int     `json:"closed_count"`
	TotalCount  int     `json:"total_count"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
}

type Queue struct {
	ID              string  `json:"id"`
	ProjectID       string  `json:"project_id"`
	Name            string  `json:"name"`
	Description     *string `json:"description,omitempty"`
	QueueType       string  `json:"queue_type"`
	IsPublic        bool    `json:"is_public"`
	DefaultPriority string  `json:"default_priority"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

// --- Project member methods ---

func (c *Client) ListMembers(projectKey string) ([]ProjectMember, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/members", url.PathEscape(projectKey))
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var members []ProjectMember
	if err := json.Unmarshal(resp.Data, &members); err != nil {
		return nil, fmt.Errorf("decode members: %w", err)
	}
	return members, nil
}

type AddMemberParams struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

func (c *Client) AddMember(projectKey string, params AddMemberParams) (*ProjectMember, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/members", url.PathEscape(projectKey))
	data, err := c.doRequest("POST", path, params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var member ProjectMember
	if err := json.Unmarshal(resp.Data, &member); err != nil {
		return nil, fmt.Errorf("decode member: %w", err)
	}
	return &member, nil
}

func (c *Client) UpdateMemberRole(projectKey, userID, role string) (*ProjectMember, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/members/%s", url.PathEscape(projectKey), url.PathEscape(userID))
	data, err := c.doRequest("PATCH", path, map[string]string{"role": role})
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var member ProjectMember
	if err := json.Unmarshal(resp.Data, &member); err != nil {
		return nil, fmt.Errorf("decode member: %w", err)
	}
	return &member, nil
}

func (c *Client) RemoveMember(projectKey, userID string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/members/%s", url.PathEscape(projectKey), url.PathEscape(userID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- Project CRUD ---

type CreateProjectParams struct {
	Name        string  `json:"name"`
	Key         string  `json:"key"`
	Description *string `json:"description,omitempty"`
}

func (c *Client) CreateProject(params CreateProjectParams) (*Project, error) {
	data, err := c.doRequest("POST", "/api/v1"+c.nsPrefix()+"/projects", params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var project Project
	if err := json.Unmarshal(resp.Data, &project); err != nil {
		return nil, fmt.Errorf("decode project: %w", err)
	}
	return &project, nil
}

func (c *Client) UpdateProject(key string, updates map[string]interface{}) (*Project, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s", url.PathEscape(key))
	data, err := c.doRequest("PATCH", path, updates)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var project Project
	if err := json.Unmarshal(resp.Data, &project); err != nil {
		return nil, fmt.Errorf("decode project: %w", err)
	}
	return &project, nil
}

func (c *Client) DeleteProject(key string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s", url.PathEscape(key))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- Work item delete ---

func (c *Client) DeleteWorkItem(projectKey string, itemNumber int) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d", url.PathEscape(projectKey), itemNumber)
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- Comment update/delete ---

func (c *Client) UpdateComment(projectKey string, itemNumber int, commentID, body string) (*Comment, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/comments/%s", url.PathEscape(projectKey), itemNumber, url.PathEscape(commentID))
	data, err := c.doRequest("PATCH", path, map[string]string{"body": body})
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var comment Comment
	if err := json.Unmarshal(resp.Data, &comment); err != nil {
		return nil, fmt.Errorf("decode comment: %w", err)
	}
	return &comment, nil
}

func (c *Client) DeleteComment(projectKey string, itemNumber int, commentID string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/comments/%s", url.PathEscape(projectKey), itemNumber, url.PathEscape(commentID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- Relation delete ---

func (c *Client) DeleteRelation(projectKey string, itemNumber int, relationID string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/relations/%s", url.PathEscape(projectKey), itemNumber, url.PathEscape(relationID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- Attachment download ---

// errAttachmentTooLarge is returned when a download exceeds its limit.
var errAttachmentTooLarge = errors.New("attachment larger than the limit")

// DownloadAttachmentTo streams an attachment into w. A limit above zero stops
// the copy with errAttachmentTooLarge once more than limit bytes arrive. It
// returns the bytes written and the response's Content-Type.
func (c *Client) DownloadAttachmentTo(projectKey string, itemNumber int, attachmentID string, w io.Writer, limit int64) (int64, string, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/attachments/%s", url.PathEscape(projectKey), itemNumber, url.PathEscape(attachmentID))
	resp, err := c.send(c.httpClient, "GET", path, nil, "")
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return 0, "", apiErrorFromBody(resp.StatusCode, body)
	}
	if limit > 0 && resp.ContentLength > limit {
		return 0, "", errAttachmentTooLarge
	}

	src := io.Reader(resp.Body)
	if limit > 0 {
		src = io.LimitReader(resp.Body, limit+1)
	}
	n, err := io.Copy(w, src)
	if err != nil {
		return n, "", c.transportError("download", err)
	}
	if limit > 0 && n > limit {
		return n, "", errAttachmentTooLarge
	}
	return n, resp.Header.Get("Content-Type"), nil
}

// DownloadAttachment downloads an attachment and saves it to destPath (stdio mode only).
func (c *Client) DownloadAttachment(projectKey string, itemNumber int, attachmentID, destPath string) (int64, error) {
	f, err := os.Create(destPath)
	if err != nil {
		return 0, fmt.Errorf("create file: %w", err)
	}
	defer f.Close()
	n, _, err := c.DownloadAttachmentTo(projectKey, itemNumber, attachmentID, f, 0)
	return n, err
}

// --- Attachment delete ---

func (c *Client) DeleteAttachment(projectKey string, itemNumber int, attachmentID string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/items/%d/attachments/%s", url.PathEscape(projectKey), itemNumber, url.PathEscape(attachmentID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- Milestone methods ---

type CreateMilestoneParams struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	DueDate     *string `json:"due_date,omitempty"`
}

func (c *Client) ListMilestones(projectKey string) ([]Milestone, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/milestones", url.PathEscape(projectKey))
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var milestones []Milestone
	if err := json.Unmarshal(resp.Data, &milestones); err != nil {
		return nil, fmt.Errorf("decode milestones: %w", err)
	}
	return milestones, nil
}

func (c *Client) CreateMilestone(projectKey string, params CreateMilestoneParams) (*Milestone, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/milestones", url.PathEscape(projectKey))
	data, err := c.doRequest("POST", path, params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var milestone Milestone
	if err := json.Unmarshal(resp.Data, &milestone); err != nil {
		return nil, fmt.Errorf("decode milestone: %w", err)
	}
	return &milestone, nil
}

func (c *Client) GetMilestone(projectKey, milestoneID string) (*Milestone, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/milestones/%s", url.PathEscape(projectKey), url.PathEscape(milestoneID))
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var milestone Milestone
	if err := json.Unmarshal(resp.Data, &milestone); err != nil {
		return nil, fmt.Errorf("decode milestone: %w", err)
	}
	return &milestone, nil
}

func (c *Client) UpdateMilestone(projectKey, milestoneID string, updates map[string]interface{}) (*Milestone, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/milestones/%s", url.PathEscape(projectKey), url.PathEscape(milestoneID))
	data, err := c.doRequest("PATCH", path, updates)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var milestone Milestone
	if err := json.Unmarshal(resp.Data, &milestone); err != nil {
		return nil, fmt.Errorf("decode milestone: %w", err)
	}
	return &milestone, nil
}

func (c *Client) DeleteMilestone(projectKey, milestoneID string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/milestones/%s", url.PathEscape(projectKey), url.PathEscape(milestoneID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- Queue methods ---

type CreateQueueParams struct {
	Name            string  `json:"name"`
	QueueType       string  `json:"queue_type"`
	Description     *string `json:"description,omitempty"`
	IsPublic        bool    `json:"is_public"`
	DefaultPriority string  `json:"default_priority,omitempty"`
}

func (c *Client) ListQueues(projectKey string) ([]Queue, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/queues", url.PathEscape(projectKey))
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var queues []Queue
	if err := json.Unmarshal(resp.Data, &queues); err != nil {
		return nil, fmt.Errorf("decode queues: %w", err)
	}
	return queues, nil
}

func (c *Client) CreateQueue(projectKey string, params CreateQueueParams) (*Queue, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/queues", url.PathEscape(projectKey))
	data, err := c.doRequest("POST", path, params)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var queue Queue
	if err := json.Unmarshal(resp.Data, &queue); err != nil {
		return nil, fmt.Errorf("decode queue: %w", err)
	}
	return &queue, nil
}

func (c *Client) GetQueue(projectKey, queueID string) (*Queue, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/queues/%s", url.PathEscape(projectKey), url.PathEscape(queueID))
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var queue Queue
	if err := json.Unmarshal(resp.Data, &queue); err != nil {
		return nil, fmt.Errorf("decode queue: %w", err)
	}
	return &queue, nil
}

func (c *Client) UpdateQueue(projectKey, queueID string, updates map[string]interface{}) (*Queue, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/queues/%s", url.PathEscape(projectKey), url.PathEscape(queueID))
	data, err := c.doRequest("PATCH", path, updates)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var queue Queue
	if err := json.Unmarshal(resp.Data, &queue); err != nil {
		return nil, fmt.Errorf("decode queue: %w", err)
	}
	return &queue, nil
}

func (c *Client) DeleteQueue(projectKey, queueID string) error {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/queues/%s", url.PathEscape(projectKey), url.PathEscape(queueID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

// --- User search ---

func (c *Client) SearchUsers(query string) ([]User, error) {
	path := "/api/v1/users?q=" + url.QueryEscape(query)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var users []User
	if err := json.Unmarshal(resp.Data, &users); err != nil {
		return nil, fmt.Errorf("decode users: %w", err)
	}
	return users, nil
}

// --- Inbox methods ---

type InboxItem struct {
	ID                  string  `json:"id"`
	WorkItemID          string  `json:"work_item_id"`
	Position            int     `json:"position"`
	DisplayID           string  `json:"display_id"`
	Title               string  `json:"title"`
	Type                string  `json:"type"`
	Status              string  `json:"status"`
	StatusCategory      string  `json:"status_category"`
	Priority            string  `json:"priority"`
	ProjectKey          string  `json:"project_key"`
	ProjectName         string  `json:"project_name"`
	AssigneeID          *string `json:"assignee_id,omitempty"`
	AssigneeDisplayName string  `json:"assignee_display_name,omitempty"`
	Description         string  `json:"description,omitempty"`
	DueDate             *string `json:"due_date,omitempty"`
	CreatedAt           string  `json:"created_at"`
	UpdatedAt           string  `json:"updated_at"`
}

type InboxList struct {
	Items   []InboxItem `json:"items"`
	Cursor  string      `json:"cursor"`
	HasMore bool        `json:"has_more"`
	Total   int         `json:"total"`
}

type ListInboxParams struct {
	Search           string
	IncludeCompleted bool
	Limit            int
}

func (c *Client) ListInbox(params ListInboxParams) (*InboxList, error) {
	q := url.Values{}
	if params.Search != "" {
		q.Set("search", params.Search)
	}
	if params.IncludeCompleted {
		q.Set("include_completed", "true")
	}
	if params.Limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", params.Limit))
	}

	path := "/api/v1/user/inbox"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}

	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var list InboxList
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		return nil, fmt.Errorf("decode inbox: %w", err)
	}
	return &list, nil
}

func (c *Client) AddToInbox(workItemID string) error {
	_, err := c.doRequest("POST", "/api/v1/user/inbox", map[string]string{"work_item_id": workItemID})
	return err
}

func (c *Client) RemoveFromInbox(inboxItemID string) error {
	path := fmt.Sprintf("/api/v1/user/inbox/%s", url.PathEscape(inboxItemID))
	_, err := c.doRequest("DELETE", path, nil)
	return err
}

func (c *Client) ReorderInboxItem(inboxItemID string, position int) error {
	path := fmt.Sprintf("/api/v1/user/inbox/%s", url.PathEscape(inboxItemID))
	_, err := c.doRequest("PATCH", path, map[string]int{"position": position})
	return err
}

func (c *Client) InboxCount() (int, error) {
	data, err := c.doRequest("GET", "/api/v1/user/inbox/count", nil)
	if err != nil {
		return 0, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, fmt.Errorf("decode response: %w", err)
	}
	var result struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return 0, fmt.Errorf("decode count: %w", err)
	}
	return result.Count, nil
}

func (c *Client) ClearCompletedInbox() (int, error) {
	data, err := c.doRequest("DELETE", "/api/v1/user/inbox/completed", nil)
	if err != nil {
		return 0, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, fmt.Errorf("decode response: %w", err)
	}
	var result struct {
		Removed int `json:"removed"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return 0, fmt.Errorf("decode result: %w", err)
	}
	return result.Removed, nil
}

func (c *Client) ListProjectStatuses(projectKey string) ([]WorkflowStatus, error) {
	path := fmt.Sprintf("/api/v1"+c.nsPrefix()+"/projects/%s/workflows/statuses", url.PathEscape(projectKey))
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	var statuses []WorkflowStatus
	if err := json.Unmarshal(resp.Data, &statuses); err != nil {
		return nil, fmt.Errorf("decode statuses: %w", err)
	}
	return statuses, nil
}
