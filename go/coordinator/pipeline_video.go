package main

import (
	"bytes"
	"image/jpeg"
	"io"
	"path"
	"strings"

	"fleet/contract"
)

const videoFrameMaxBytes = 700_000

type pipelineVideoOptions struct {
	AspectRatio *string `json:"aspect_ratio,omitempty"`
	Image       *string `json:"image,omitempty"`
	Seconds     *int64  `json:"seconds,omitempty"`
}

func videoRunOptions(q *Request, r *contract.PipelineRunRequest) (*pipelineVideoOptions, error) {
	body := recOf(q.body)
	for _, name := range []string{"image", "seconds", "aspect_ratio"} {
		if string(body[name]) == "null" {
			return nil, fail(400, name+" cannot be null")
		}
	}
	if r.Image == nil && r.Seconds == nil && r.AspectRatio == nil {
		return nil, nil
	}
	if r.Seconds != nil && (*r.Seconds < 3 || *r.Seconds > 15) {
		return nil, fail(400, "seconds must be a whole number from 3 to 15")
	}
	if r.AspectRatio != nil && *r.AspectRatio != "9:16" && *r.AspectRatio != "16:9" {
		return nil, fail(400, "aspect_ratio must be 9:16 or 16:9")
	}
	if r.Image != nil {
		switch strings.ToLower(path.Ext(*r.Image)) {
		case ".jpg", ".jpeg":
		default:
			return nil, fail(400, "image must name a .jpg or .jpeg inputs.path")
		}
	}
	return &pipelineVideoOptions{Image: r.Image, Seconds: r.Seconds, AspectRatio: r.AspectRatio}, nil
}

// Validate the whole JPEG before any paid step. Hold memory admission for the
// decoded image as well as the compressed request. The nonblocking reservation
// also works when the caller already holds the Hub transport's reservation.
func validateVideoJPEG(data []byte) error {
	if len(data) == 0 || len(data) > videoFrameMaxBytes {
		return fail(400, "A first-frame JPEG must contain 1 to 700000 bytes")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width == 0 || cfg.Height == 0 {
		return fail(400, "Invalid first-frame JPEG")
	}
	// Progressive JPEG can keep coefficients in addition to four image planes.
	memory := int64((cfg.Width+31)&^31) * int64((cfg.Height+31)&^31) * 16
	if !uploadMemory.tryAcquire(memory) {
		return fail(503, "First-frame JPEG exceeds the available decode memory")
	}
	defer uploadMemory.release(memory)
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		return fail(400, "Invalid first-frame JPEG")
	}
	return nil
}

func pipelineVideoFrameSHA(q *Request, projectID, image string, files []fileRef) (string, error) {
	var artifactID string
	for _, file := range files {
		if file.Path == "example/"+image {
			artifactID = file.ArtifactID
			break
		}
	}
	if artifactID == "" {
		return "", fail(400, "image must name exactly one inputs.path backed by a stored JPEG artifact")
	}
	var digest string
	var data []byte
	err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		ctx := withTx(q)
		row, err := artifactRow(ctx, q.app, artifactID)
		if err != nil {
			return err
		}
		if deref(row.ProjectID) != projectID {
			return fail(404, "Unknown artifact")
		}
		if row.MediaType != "image/jpeg" || row.Size <= 0 || row.Size > videoFrameMaxBytes {
			return fail(400, "image requires a JPEG artifact of 1 to 700000 bytes")
		}
		open, err := artifactReadStored(ctx, q.app, row, nil, nil, false)
		if err != nil {
			return err
		}
		r, err := open()
		if err != nil {
			return err
		}
		defer r.Close()
		data, err = io.ReadAll(io.LimitReader(r, videoFrameMaxBytes+1))
		if err != nil {
			return err
		}
		digest = row.ContentHash
		if int64(len(data)) != row.Size || sha256hex(data) != digest {
			return fail(409, "Stored first-frame bytes differ from the artifact")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if err := validateVideoJPEG(data); err != nil {
		return "", err
	}
	return digest, nil
}
