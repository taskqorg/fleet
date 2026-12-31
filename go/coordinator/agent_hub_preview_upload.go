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
const hubPreviewRequestBytes = (uploadPartBytes+2)/3*4 + agentHubMaxRequestBodySize

type hubPreviewUploadPin struct {
	Connection string `json:"connection"`
	SHA256     string `json:"sha256"`
}

// A write holds the same connection row that revocation updates until commit.
func checkPreviewConnection(q *Request, connection, email string, lock bool) error {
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

func (a *App) dispatchHubPreviewUpload(ctx context.Context, auth *hubAuthContext, raw json.RawMessage) (hubToolOutcome, error) {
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
		return out, fail(400, "Invalid private preview upload arguments")
	}
	if in.Project != "fleet" || !mayWriteProject(auth.person) {
		return out, fail(403, "Private preview upload requires Fleet project write access")
	}
	if _, err := a.verifyHubProjectAccess(ctx, auth.person, in.Project); err != nil {
		return out, err
	}
	out.projectID = &in.Project
	q := scopedRequest(ctx, a, auth.person)
	if in.UploadID == "" {
		if in.Offset != nil || in.Data != nil || in.Size == nil || *in.Size <= 0 ||
			*in.Size > contract.PrivatePreviewPackageBytes || !labSha.MatchString(in.SHA256) {
			return out, fail(400, "Begin takes the package size and lowercase SHA-256")
		}
		var u upload
		err := a.store.Write(ctx, q, nil, func(q *Request) error {
			if err := checkPreviewConnection(q, auth.connID, auth.person.Email, true); err != nil {
				return err
			}
			var err error
			u, err = uploadInsert(q, auth.person.Email, "preview.json", "application/json", *in.Size, nil, &in.Project,
				&hubPreviewUploadPin{Connection: auth.connID, SHA256: in.SHA256})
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
	if u.Preview == nil || u.Preview.Connection != auth.connID || deref(u.ProjectID) != in.Project {
		return out, fail(404, "Unknown upload")
	}
	if in.Offset != nil {
		offset := *in.Offset
		size := int64(len(in.Data))
		if offset < 0 || offset >= u.Size || u.PartBytes <= 0 || offset%u.PartBytes != 0 ||
			size != min(u.Size-offset, u.PartBytes) {
			return out, fail(400, "Part does not fit the package size and part grid")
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
		return out, err
	}
	out.result = uploadProgress{Received: u.Received}
	return out, nil
}
