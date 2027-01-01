package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/mcpserve"

	"github.com/jackc/pgx/v5"
)

const hubPreviewUploadTool = "private_preview_upload"
const hubVideoFrameUploadTool = "video_frame_upload"
const hubVideoFrameRequestBytes = (videoFrameMaxBytes+2)/3*4 + agentHubMaxRequestBodySize
const hubPreviewRequestBytes = (uploadPartBytes+2)/3*4 + agentHubMaxRequestBodySize

type hubUploadPin struct {
	Connection string `json:"connection"`
	SHA256     string `json:"sha256"`
	VideoFrame bool   `json:"videoFrame,omitempty"`
}

// A write holds the same connection row that revocation updates until commit.
func checkUploadConnection(q *Request, connection, email string, lock bool) error {
	var active bool
	var err error
	if lock {
		active, err = q.db().AgentConnectionActiveShare(q.ctx(), db.AgentConnectionActiveShareParams{ID: connection, PersonEmail: email})
	} else {
		var row db.AgentConnection
		row, err = q.db().AgentConnectionGet(q.ctx(), connection)
		active = row.RevokedAt == nil && row.PersonEmail == email
	}
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !active {
		return fail(403, "The outside agent connection was revoked")
	}
	return err
}

func hubPreviewUploadSpec() mcpserve.Tool {
	return mcpserve.Tool{
		Name:        hubPreviewUploadTool,
		Description: "Upload a private Fleet preview package through MCP. Begin with size and SHA-256. Send each returned part size in base64 using the upload ID and byte offset. Query the receipt with the upload ID alone.",
		InputSchema: jsonBytes(hubToolSchema{Type: "object", Required: []string{"projectId"}, Properties: map[string]hubSchemaProp{
			"projectId": hubProjectProp([]string{"fleet"}),
			"size":      {Type: "integer"}, "sha256": {Type: "string"}, "uploadId": {Type: "string"},
			"offset": {Type: "integer"}, "data": {Type: "string", Description: "Base64 for one part. Use the begin receipt's part size, except for the final remainder."},
		}}),
	}
}

func hubVideoFrameUploadSpec(projects []string) mcpserve.Tool {
	return mcpserve.Tool{
		Name:        hubVideoFrameUploadTool,
		Description: "Store a local JPEG first frame for video-make in a writable project. Begin with size and SHA-256. Send the JPEG as one base64 part at offset 0. Read the stored receipt with uploadId.",
		InputSchema: jsonBytes(hubToolSchema{Type: "object", Required: []string{"projectId"}, Properties: map[string]hubSchemaProp{
			"projectId": hubProjectProp(projects),
			"size":      {Type: "integer", Minimum: new(1), Maximum: new(videoFrameMaxBytes)},
			"sha256":    {Type: "string", Description: "Lowercase SHA-256 of the JPEG bytes."},
			"uploadId":  {Type: "string"},
			"offset":    {Type: "integer", Minimum: new(0), Maximum: new(0)},
			"data":      {Type: "string", Description: "Base64 of the JPEG bytes."},
		}}),
	}
}

func hubUploadTool(tool string) bool {
	return tool == hubPreviewUploadTool || tool == hubVideoFrameUploadTool
}

func (a *App) dispatchHubUpload(ctx context.Context, auth *hubAuthContext, tool string, raw json.RawMessage) (hubToolOutcome, error) {
	out := hubToolOutcome{}
	var in struct {
		Project  string `json:"projectId"`
		Size     *int64 `json:"size"`
		SHA256   string `json:"sha256"`
		UploadID string `json:"uploadId"`
		Offset   *int64 `json:"offset"`
		Data     []byte `json:"data"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil {
		return out, fail(400, "Invalid upload arguments")
	}
	videoFrame := tool == hubVideoFrameUploadTool
	if !mayWriteProject(auth.person) || (!videoFrame && in.Project != "fleet") {
		return out, fail(403, "Upload requires project write access")
	}
	if project, err := a.verifyHubProjectAccess(ctx, auth.person, in.Project); err != nil {
		return out, err
	} else if project.ID != in.Project {
		return out, fail(400, "Use the exact projectId from tools/list")
	}
	out.projectID = &in.Project
	q := scopedRequest(ctx, a, auth.person)
	if in.UploadID == "" {
		name, media, limit := "preview.json", "application/json", int64(contract.PrivatePreviewPackageBytes)
		if videoFrame {
			name, media, limit = "first.jpg", "image/jpeg", videoFrameMaxBytes
		}
		if in.Offset != nil || in.Data != nil || in.Size == nil || *in.Size <= 0 ||
			*in.Size > limit || !shaPattern.MatchString(in.SHA256) {
			return out, failf(400, "Begin takes a size from 1 to %d bytes and lowercase SHA-256", limit)
		}
		var u upload
		err := a.store.Write(ctx, q, nil, func(q *Request) error {
			if err := checkUploadConnection(q, auth.connID, auth.person.Email, true); err != nil {
				return err
			}
			var err error
			u, err = uploadInsert(q, auth.person.Email, name, media, *in.Size, nil, &in.Project,
				&hubUploadPin{Connection: auth.connID, SHA256: in.SHA256, VideoFrame: videoFrame})
			return err
		})
		out.result = map[string]any{"uploadId": u.ID, "partBytes": u.PartBytes}
		return out, err
	}
	if !uploadIDPattern.MatchString(in.UploadID) || in.Size != nil || in.SHA256 != "" ||
		(in.Offset == nil) != (in.Data == nil) {
		return out, fail(400, "Send one part with uploadId, offset and data, or read with uploadId alone")
	}
	ctx = context.WithoutCancel(ctx)
	defer uploadLock(in.UploadID)()
	u, err := a.uploadRecord(ctx, auth.person, in.UploadID)
	if err != nil {
		return out, err
	}
	if u.Hub == nil || u.Hub.VideoFrame != videoFrame || u.Hub.Connection != auth.connID || deref(u.ProjectID) != in.Project {
		return out, fail(404, "Unknown upload")
	}
	if in.Offset != nil {
		offset := *in.Offset
		size := int64(len(in.Data))
		if offset < 0 || offset >= u.Size || u.PartBytes <= 0 || offset%u.PartBytes != 0 ||
			size != min(u.Size-offset, u.PartBytes) {
			return out, fail(400, "Part does not fit the package size and part grid")
		}
		if videoFrame {
			if sha256hex(in.Data) != u.Hub.SHA256 {
				return out, fail(409, "JPEG bytes differ from the submitted digest")
			}
			if offset == u.Received {
				if err := validateVideoJPEGHeader(in.Data); err != nil {
					return out, err
				}
			}
		}
		if offset > u.Received {
			return out, uploadConflict(409, "Part out of order", u.Received)
		}
		if offset == u.Received {
			if err := a.uploadWritePart(ctx, auth.person, u.ID, offset, in.Data, func() {}); err != nil {
				return out, err
			}
			u.Received += size
		}
	}
	if u.Received == u.Size {
		out.result, err = a.finishUpload(ctx, auth.person, u.ID)
		if view, ok := out.result.(contract.ArtifactView); videoFrame && ok {
			out.result = map[string]any{"id": view.Id, "sha256": view.Sha256, "size": view.Size, "mediaType": view.MediaType}
		}
		return out, err
	}
	out.result = uploadProgress{Received: u.Received}
	return out, nil
}
