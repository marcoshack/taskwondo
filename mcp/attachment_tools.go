package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
)

// serveInfo is what serve-mode tools need beyond the credential: the inline
// attachment cap and the public web URL for links.
type serveInfo struct {
	maxAttachmentBytes int64
	webBaseURL         string
}

func withServeInfo(ctx context.Context, info *serveInfo) context.Context {
	return context.WithValue(ctx, ctxKeyServeInfo, info)
}

func serveInfoFrom(ctx context.Context) *serveInfo {
	info, _ := ctx.Value(ctxKeyServeInfo).(*serveInfo)
	if info == nil {
		return &serveInfo{maxAttachmentBytes: defaultMaxAttachmentBytes}
	}
	return info
}

const defaultMaxAttachmentBytes int64 = 10 << 20

// uploadAttachmentTool takes a local path in stdio mode and inline content in
// serve mode, where no tool may touch the container's filesystem.
func uploadAttachmentTool(m toolMode) mcp.Tool {
	if m == modeServe {
		return mcp.NewTool("upload_attachment",
			mcp.WithDescription("Upload a file attachment to a work item. The file content is passed inline, base64-encoded."),
			mcp.WithString("display_id", mcp.Required(), mcp.Description("Work item display ID, e.g. TF-141")),
			mcp.WithString("filename", mcp.Required(), mcp.Description("File name to store the attachment under, e.g. report.pdf")),
			mcp.WithString("content_base64", mcp.Required(), mcp.Description("The file's content, base64-encoded")),
			mcp.WithString("content_type", mcp.Description("Optional MIME type, e.g. application/pdf")),
			mcp.WithString("comment", mcp.Description("Optional comment describing the attachment")),
		)
	}
	return mcp.NewTool("upload_attachment",
		mcp.WithDescription("Upload a file attachment to a work item"),
		mcp.WithString("display_id", mcp.Required(), mcp.Description("Work item display ID, e.g. TF-141")),
		mcp.WithString("file_path", mcp.Required(), mcp.Description("Absolute path to the local file to upload")),
		mcp.WithString("comment", mcp.Description("Optional comment describing the attachment")),
	)
}

// downloadAttachmentTool writes to a local path in stdio mode and returns the
// file inline in serve mode.
func downloadAttachmentTool(m toolMode) mcp.Tool {
	if m == modeServe {
		return mcp.NewTool("download_attachment",
			mcp.WithDescription("Download a file attachment from a work item. Text files are returned as text, anything else as an embedded base64 resource."),
			mcp.WithString("display_id", mcp.Required(), mcp.Description("Work item display ID, e.g. TF-141")),
			mcp.WithString("attachment_id", mcp.Required(), mcp.Description("Attachment UUID to download (from list_attachments)")),
		)
	}
	return mcp.NewTool("download_attachment",
		mcp.WithDescription("Download a file attachment from a work item to a local path"),
		mcp.WithString("display_id", mcp.Required(), mcp.Description("Work item display ID, e.g. TF-141")),
		mcp.WithString("attachment_id", mcp.Required(), mcp.Description("Attachment UUID to download (from list_attachments)")),
		mcp.WithString("file_path", mcp.Required(), mcp.Description("Absolute path to save the downloaded file to")),
	)
}

// handleUploadAttachmentFile is the stdio upload: it reads a local file.
func handleUploadAttachmentFile(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	displayID, err := request.RequireString("display_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	filePath, err := request.RequireString("file_path")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	client, projectKey, itemNumber, prompt, err := getClientForDisplayID(ctx, displayID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if prompt != "" {
		return mcp.NewToolResultText(prompt), nil
	}

	if _, err := os.Stat(filePath); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("File not found: %v", err)), nil
	}

	comment := request.GetString("comment", "")

	attachment, err := client.UploadAttachmentFile(projectKey, itemNumber, filePath, comment)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to upload attachment: %v", err)), nil
	}
	return uploadResult(displayID, attachment), nil
}

// handleUploadAttachmentInline is the serve-mode upload: the content arrives
// base64-encoded in the call and never touches disk.
func handleUploadAttachmentInline(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	displayID, err := request.RequireString("display_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	filename, err := request.RequireString("filename")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if strings.TrimSpace(filename) == "" {
		return mcp.NewToolResultError("filename is required"), nil
	}
	encoded, err := request.RequireString("content_base64")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	contentType := strings.TrimSpace(request.GetString("content_type", ""))
	if contentType != "" {
		if _, _, err := mime.ParseMediaType(contentType); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Invalid content_type %q", contentType)), nil
		}
	}

	limit := serveInfoFrom(ctx).maxAttachmentBytes
	tooLarge := fmt.Sprintf("File is larger than %s MiB; upload it in the web app.", formatMiB(limit))
	if int64(base64.StdEncoding.DecodedLen(len(encoded))) > limit+2 {
		return mcp.NewToolResultError(tooLarge), nil
	}
	content, err := decodeBase64(encoded)
	if err != nil {
		return mcp.NewToolResultError("content_base64 is not valid base64"), nil
	}
	if int64(len(content)) > limit {
		return mcp.NewToolResultError(tooLarge), nil
	}

	client, projectKey, itemNumber, prompt, err := getClientForDisplayID(ctx, displayID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if prompt != "" {
		return mcp.NewToolResultText(prompt), nil
	}

	attachment, err := client.UploadAttachment(projectKey, itemNumber, filename, content, contentType, request.GetString("comment", ""))
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to upload attachment: %v", err)), nil
	}
	return uploadResult(displayID, attachment), nil
}

func uploadResult(displayID string, attachment *Attachment) *mcp.CallToolResult {
	return mcp.NewToolResultText(fmt.Sprintf("Uploaded %s to %s (%s, %d bytes)\nID: %s\nDownload: %s",
		attachment.Filename, displayID, attachment.ContentType, attachment.SizeBytes,
		attachment.ID, attachment.DownloadURL))
}

// decodeBase64 accepts standard and URL-safe alphabets, padded or not, and
// ignores line breaks some encoders insert. It picks the one encoding the
// input can be and decodes once, so a large upload is not copied for
// every attempt.
func decodeBase64(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\n\r\t ") {
		s = strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, s)
	}
	urlSafe := strings.ContainsAny(s, "-_")
	padded := strings.HasSuffix(s, "=") || len(s)%4 == 0
	var enc *base64.Encoding
	switch {
	case urlSafe && padded:
		enc = base64.URLEncoding
	case urlSafe:
		enc = base64.RawURLEncoding
	case padded:
		enc = base64.StdEncoding
	default:
		enc = base64.RawStdEncoding
	}
	b, err := enc.DecodeString(s)
	if err != nil {
		return nil, errors.New("invalid base64")
	}
	return b, nil
}

// handleDownloadAttachmentFile is the stdio download: it writes a local file.
func handleDownloadAttachmentFile(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	displayID, err := request.RequireString("display_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	attachmentID, err := request.RequireString("attachment_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	filePath, err := request.RequireString("file_path")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	client, projectKey, itemNumber, prompt, err := getClientForDisplayID(ctx, displayID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if prompt != "" {
		return mcp.NewToolResultText(prompt), nil
	}

	n, err := client.DownloadAttachment(projectKey, itemNumber, attachmentID, filePath)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to download attachment: %v", err)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Downloaded attachment %s from %s to %s (%d bytes)", attachmentID, displayID, filePath, n)), nil
}

// handleDownloadAttachmentInline is the serve-mode download: the file comes
// back in the result, held in memory for the call only, up to the cap.
func handleDownloadAttachmentInline(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	displayID, err := request.RequireString("display_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	attachmentID, err := request.RequireString("attachment_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	client, projectKey, itemNumber, prompt, err := getClientForDisplayID(ctx, displayID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if prompt != "" {
		return mcp.NewToolResultText(prompt), nil
	}

	attachments, err := client.ListAttachments(projectKey, itemNumber)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to list attachments: %v", err)), nil
	}
	var att *Attachment
	for i := range attachments {
		if attachments[i].ID == attachmentID {
			att = &attachments[i]
			break
		}
	}
	if att == nil {
		return mcp.NewToolResultError(fmt.Sprintf("Attachment %s not found on %s. Use list_attachments to see its attachments.", attachmentID, displayID)), nil
	}

	info := serveInfoFrom(ctx)
	limit := info.maxAttachmentBytes
	tooLarge := func(size int64) *mcp.CallToolResult {
		return mcp.NewToolResultText(fmt.Sprintf(
			"%s is %d bytes, larger than the %s MiB this server returns inline. Download it in the web app: %s",
			att.Filename, size, formatMiB(limit), workItemWebURL(info.webBaseURL, client.namespace, projectKey, itemNumber)))
	}
	if att.SizeBytes > limit {
		return tooLarge(att.SizeBytes), nil
	}

	// Sized from the listing, so the buffer is not regrown (and copied) as
	// the download arrives.
	var buf bytes.Buffer
	if att.SizeBytes > 0 {
		buf.Grow(int(att.SizeBytes) + 1)
	}
	n, respType, err := client.DownloadAttachmentTo(projectKey, itemNumber, attachmentID, &buf, limit)
	if errors.Is(err, errAttachmentTooLarge) {
		size := att.SizeBytes
		if n > size {
			size = n
		}
		return tooLarge(size), nil
	}
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to download attachment: %v", err)), nil
	}

	contentType := att.ContentType
	if contentType == "" {
		contentType = respType
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	summary := fmt.Sprintf("Attachment %s from %s (%s, %d bytes)", att.Filename, displayID, contentType, n)

	if isTextMediaType(contentType) && utf8.Valid(buf.Bytes()) {
		return &mcp.CallToolResult{Content: []mcp.Content{
			mcp.NewTextContent(summary + ":"),
			mcp.NewTextContent(buf.String()),
		}}, nil
	}
	resourceURI := info.webBaseURL + "/api/v1" + client.nsPrefix() + "/projects/" + url.PathEscape(projectKey) +
		fmt.Sprintf("/items/%d/attachments/", itemNumber) + url.PathEscape(attachmentID)
	return &mcp.CallToolResult{Content: []mcp.Content{
		mcp.NewTextContent(summary),
		mcp.NewEmbeddedResource(mcp.BlobResourceContents{
			URI:      resourceURI,
			MIMEType: contentType,
			Blob:     base64.StdEncoding.EncodeToString(buf.Bytes()),
		}),
	}}, nil
}

// isTextMediaType reports whether an attachment is returned as text content.
func isTextMediaType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	return strings.HasPrefix(mediaType, "text/") || mediaType == "application/json"
}

func formatMiB(n int64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", float64(n)/(1<<20)), "0"), ".")
}

// workItemWebURL links to a work item in the web app ("d" is the default
// namespace's URL segment).
func workItemWebURL(base, namespace, projectKey string, itemNumber int) string {
	seg := namespace
	if seg == "" || seg == "default" {
		seg = "d"
	}
	return fmt.Sprintf("%s/%s/projects/%s/items/%d", base, url.PathEscape(seg), url.PathEscape(projectKey), itemNumber)
}
