package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Give the next poll a chance to pick up the rest of an album split across replies.
const telegramAlbumQuiet = 2 * telegramPollEvery

type tgFile struct {
	ID     string `json:"file_id"`
	Name   string `json:"file_name"`
	MIME   string `json:"mime_type"`
	Width  int64  `json:"width"`
	Height int64  `json:"height"`
}

type tgInboundFile struct {
	update db.TelegramUpdate
	file   tgFile
	voice  bool
}

func (m *tgMessage) hasMedia() bool {
	return len(m.Photo) > 0 || m.Document != nil || m.Voice != nil || m.MediaGroup != ""
}

func (m *tgMessage) inboundFile(row db.TelegramUpdate) tgInboundFile {
	f := tgInboundFile{update: row}
	switch {
	case len(m.Photo) > 0:
		f.file = slices.MaxFunc(m.Photo, func(a, b tgFile) int {
			return cmp.Compare(a.Width*a.Height, b.Width*b.Height)
		})
		f.file.Name, f.file.MIME = "photo.jpg", "image/jpeg"
	case m.Document != nil:
		f.file = *m.Document
	case m.Voice != nil:
		f.file, f.voice = *m.Voice, true
		voiceType, _, _ := strings.Cut(f.file.MIME, ";")
		f.file.MIME = firstString(voiceType, "audio/ogg")
		switch f.file.MIME {
		case "audio/mpeg":
			f.file.Name = "voice.mp3"
		case "audio/mp4", "audio/x-m4a":
			f.file.Name = "voice.m4a"
		default:
			f.file.Name = "voice.ogg"
		}
	case m.MediaGroup != "" && m.Video != nil:
		f.file = *m.Video
		f.file.Name = firstString(f.file.Name, "video.mp4")
	case m.MediaGroup != "" && m.Audio != nil:
		f.file = *m.Audio
		f.file.Name = firstString(f.file.Name, "audio")
	case m.MediaGroup != "" && m.LivePhoto != nil:
		f.file = *m.LivePhoto
		f.file.Name = "live-photo.mp4"
	}
	return f
}

// This watermark advances only after a poll has journalled every returned update and had room for more.
func telegramAlbumPollComplete(started time.Time) {
	telegramHealth.Lock()
	telegramHealth.albumPolledThrough = started
	telegramHealth.Unlock()
}

func telegramAlbumRows(q *Request, leader string, m *tgMessage) ([]db.TelegramUpdate, error) {
	return q.db().TelegramAlbumPending(q.ctx(), db.TelegramAlbumPendingParams{
		Leader: leader, ChatID: &m.Chat.ID, FromID: &m.From.ID, MediaGroup: m.MediaGroup, Topic: strconv.FormatInt(m.thread(), 10),
	})
}

// Freeze the album before routing. A new member already journalled during staging can still join before submission.
func telegramInboundMedia(q *Request, now time.Time, row *db.TelegramUpdate, m *tgMessage) (bool, error) {
	if m.MediaGroup == "" {
		m.media = []tgInboundFile{m.inboundFile(*row)}
		return true, nil
	}
	if row.AlbumLeader != nil && *row.AlbumLeader != row.ID {
		return false, nil
	}
	telegramHealth.Lock()
	polledThrough := telegramHealth.albumPolledThrough
	telegramHealth.Unlock()
	members, err := telegramAlbumRows(q, row.ID, m)
	if err != nil || len(members) == 0 {
		return false, err
	}
	if members[0].ID != row.ID {
		at := members[0].NextAttemptAt
		if at.Before(now) {
			at = now.Add(telegramPollEvery)
		}
		return false, kitSchedule(q, "telegram-intake", row.ID, at)
	}
	var quietAt time.Time
	var ids []string
	for _, member := range members {
		if member.AlbumLeader != nil {
			continue
		}
		if after := member.ReceivedAt.Add(telegramAlbumQuiet); after.After(quietAt) {
			quietAt = after
		}
		ids = append(ids, member.ID)
	}
	if polledThrough.Before(quietAt) {
		if !quietAt.After(now) {
			quietAt = now.Add(telegramPollEvery)
		}
		return false, kitSchedule(q, "telegram-intake", row.ID, quietAt)
	}
	if len(ids) != 0 {
		if err := q.db().TelegramAlbumFreeze(q.ctx(), db.TelegramAlbumFreezeParams{Leader: &row.ID, Members: ids}); err != nil {
			return false, err
		}
	}

	var captions []string
	for _, member := range members {
		var update tgUpdate
		if json.Unmarshal(member.Payload, &update) != nil || update.Message == nil {
			return false, fail(500, "Telegram album journal is unreadable")
		}
		item := update.Message
		if item.From == nil || item.From.ID != m.From.ID || item.From.IsBot ||
			item.Chat.ID != m.Chat.ID || item.thread() != m.thread() || item.MediaGroup != m.MediaGroup {
			return false, fail(500, "Telegram album members differ in room or sender")
		}
		m.media = append(m.media, item.inboundFile(member))
		if text := messageText(item); text != "" {
			captions = append(captions, text)
		}
		if m.ReplyToMessage == nil {
			m.ReplyToMessage = item.ReplyToMessage
		}
	}
	m.Text = strings.Join(captions, "\n\n")
	return true, nil
}

func telegramOpenForMessage(q *Request, roomID string, m *tgMessage, p *Person) ([]db.TelegramWork, error) {
	open, err := q.db().TelegramWorkOpen(q.ctx(), roomID)
	if err != nil || !m.hasMedia() {
		return open, err
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, p.Email)
	if err != nil {
		return nil, err
	}
	allowed := open[:0]
	for _, w := range open {
		session, err := sessionMaybe(q, w.SessionID)
		if err != nil {
			return nil, err
		}
		if session != nil && session.ArchivedAt == nil && mayWriteIn(person, session.ProjectID) {
			allowed = append(allowed, w)
		}
	}
	return allowed, nil
}

type tgMediaRoute struct {
	Target  tgTarget
	Project string
	Sender  string
}

func telegramPinMediaRoute(q *Request, row *db.TelegramUpdate, room db.TelegramRoom, tp db.TelegramPerson, p *Person, t tgTarget) (tgMediaRoute, error) {
	route := tgMediaRoute{Target: t, Project: room.ProjectHint, Sender: tp.Email}
	if len(row.MediaRoute) != 0 {
		if json.Unmarshal(row.MediaRoute, &route) != nil || route.Sender != tp.Email {
			return route, fail(403, "The Telegram attachment destination is no longer available")
		}
		return route, nil
	}
	switch {
	case t.NewHome:
		route.Project = ""
	case t.SessionID != "":
		s, err := sessionByID(q, t.SessionID)
		if err != nil {
			return route, telegramSafeMediaError(err)
		}
		route.Project = s.ProjectID
	}
	if !mayWriteIn(p, route.Project) {
		return route, fail(403, "The Telegram attachment destination is no longer available")
	}
	return route, q.db().TelegramMediaRoute(q.ctx(), db.TelegramMediaRouteParams{ID: row.ID, Route: jsonBytes(route)})
}

func telegramCheckMediaRoute(q *Request, roomID string, from int64, route tgMediaRoute) (bool, error) {
	if q.person.Email != route.Sender || !mayWriteIn(q.person, route.Project) {
		return false, nil
	}
	t := route.Target
	valid, err := unscoped(q, func() (bool, error) {
		link, err := q.db().TelegramPersonByUser(q.ctx(), from)
		if err != nil {
			return false, err
		}
		if link.Email != route.Sender {
			return false, nil
		}
		if t.NewHome {
			return route.Project == "", nil
		}
		if t.SessionID == "" {
			room, err := q.db().TelegramRoomGet(q.ctx(), roomID)
			return room.ProjectHint == route.Project && q.person.MachineProjects == nil, err
		}
		w, err := q.db().TelegramWorkGet(q.ctx(), t.WorkID)
		return w.RoomID == roomID && w.SessionID == t.SessionID && w.ClosedAt == nil, err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || !valid {
		return false, err
	}
	if t.SessionID == "" {
		return route.Project == "" || projectSettingsOf(q, route.Project) != nil, nil
	}
	s, err := sessionByID(q, t.SessionID)
	if err != nil {
		return false, err
	}
	if s.ArchivedAt != nil || s.DirectorAccessRevokedAt != nil || s.ProjectID != route.Project {
		return false, nil
	}
	if err := machineTaskConversation(q, s); err != nil {
		return false, err
	}
	if s.PendingTransition != nil {
		target, err := messageRunTarget(q, s)
		if err != nil || target.ProjectID != route.Project {
			return false, err
		}
	}
	if s.TaskID != "" && !fullAccess(q.person) {
		if err := checkNewTurnAccess(q, s); err != nil {
			return false, err
		}
	}
	return true, nil
}

func telegramMediaRetry(err error, c *kitClaim) bool {
	if err == nil || c.Attempts >= kitFailingAttempts() {
		return false
	}
	var h *HTTPError
	return !errors.As(err, &h) || h.Code == 429 || h.Code >= 500
}

func telegramSafeMediaError(err error) error {
	if err == nil {
		return nil
	}
	var coded *codedError
	if errors.As(err, &coded) && coded.code == "no_store" {
		return fail(503, "Telegram attachment storage is temporarily unavailable")
	}
	var h *HTTPError
	if errors.As(err, &h) {
		switch h.Code {
		case 401, 403, 404:
			return fail(403, "The Telegram attachment destination is no longer available")
		case 400, 409, 413, 422:
			return fail(h.Code, "Fleet could not accept the Telegram attachment")
		}
	}
	return fail(503, "Telegram attachment transfer is temporarily unavailable")
}

func telegramStageMedia(ctx context.Context, a *App, route tgMediaRoute, m *tgMessage, text string) ([]string, string, error) {
	if len(m.media) == 0 || slices.ContainsFunc(m.media, func(item tgInboundFile) bool { return item.file.ID == "" }) {
		return nil, "", fail(422, "This Telegram attachment type is unavailable")
	}
	p, err := a.resolveAccess(ctx, route.Sender)
	if err != nil {
		return nil, "", telegramSafeMediaError(err)
	}
	scope := scopedRequest(ctx, a, p)
	roomID := telegramRoomID(m.Chat.ID, m.thread())
	check := func(q *Request) error {
		if err := refreshRequestAccess(q); err != nil {
			return err
		}
		ok, err := telegramCheckMediaRoute(q, roomID, m.From.ID, route)
		if err == nil && !ok {
			return fail(403, "The Telegram attachment destination is no longer available")
		}
		return err
	}

	dir, err := os.MkdirTemp("", "fleet-telegram-")
	if err != nil {
		return nil, "", telegramSafeMediaError(err)
	}
	defer os.RemoveAll(dir)
	var ids []string
	for _, item := range m.media {
		id, transcript, err := telegramStageFile(scope, route, item, dir, check)
		if err != nil {
			return nil, "", telegramSafeMediaError(err)
		}
		ids = append(ids, id)
		if item.voice {
			if transcript == "" {
				transcript = "[Voice transcription unavailable]"
			}
			if text != "" {
				text += "\n\n"
			}
			text += transcript
		}
	}
	return ids, text, nil
}

func telegramStageFile(q *Request, route tgMediaRoute, item tgInboundFile, dir string, check func(*Request) error) (string, string, error) {
	ctx, a, p := q.ctx(), q.app, q.person
	checkRoute := func() error { return a.store.Read(ctx, q, check) }
	if err := checkRoute(); err != nil {
		return "", "", err
	}
	var u upload
	if item.update.MediaUpload != nil {
		var err error
		u, err = a.uploadRecord(ctx, p, *item.update.MediaUpload)
		if err != nil {
			// The upload sweep may have removed an expired receipt. The sender and destination remain pinned.
			var h *HTTPError
			if !errors.As(err, &h) || h.Code != 404 {
				return "", "", err
			}
			u = upload{}
		}
	}
	if u.ID != "" && (deref(u.ProjectID) != route.Project || deref(u.SessionID) != route.Target.SessionID) {
		return "", "", fail(403, "Telegram attachment upload scope changed")
	}
	transcript := deref(item.update.VoiceTranscript)
	needsVoice := item.voice && item.update.VoiceTranscript == nil
	if u.ArtifactID != nil && !needsVoice {
		return *u.ArtifactID, transcript, nil
	}
	token, release, err := readTokenFor(ctx, a, telegramConn, "")
	if err != nil {
		return "", "", err
	}
	if err := checkRoute(); err != nil {
		release()
		return "", "", err
	}
	const downloadTool = "download_file"
	line := contract.GatewayDownload(ctx, gatewayTarget(token, true), telegramConn, downloadTool,
		jsonBytes(map[string]string{"file_id": item.file.ID}), contract.Download{Root: dir})
	release()
	grantRefused(telegramConn, downloadTool, line)
	if line.Outcome != contract.CallOutcomeOk {
		if line.Status == 413 || deref(line.ErrorCode) == "provider-400" {
			return "", "", fail(422, "Telegram refused the file")
		}
		return "", "", fail(503, "Telegram file download failed")
	}
	var data struct {
		Path   string `json:"path"`
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
	}
	if json.Unmarshal(line.Output, &data) != nil || data.Path == "" || data.SHA256 == "" {
		return "", "", fail(503, "Telegram file download is incomplete")
	}
	defer os.Remove(data.Path)
	if err := checkRoute(); err != nil {
		return "", "", err
	}
	file, err := os.Open(data.Path)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	if u.ID == "" {
		err := a.store.Write(ctx, q, nil, func(q *Request) error {
			if err := check(q); err != nil {
				return err
			}
			var err error
			u, err = uploadInsert(q, p.Email, firstString(item.file.Name, "document"), item.file.MIME,
				data.Bytes, strPtr(route.Target.SessionID), strPtr(route.Project), nil)
			if err != nil {
				return err
			}
			_, err = unscoped(q, func() (bool, error) {
				return true, q.db().TelegramMediaUpload(q.ctx(), db.TelegramMediaUploadParams{ID: item.update.ID, Upload: &u.ID})
			})
			return err
		})
		if err != nil {
			return "", "", err
		}
	}
	if u.Size != data.Bytes {
		return "", "", fail(409, "Telegram attachment size changed")
	}
	if u.ArtifactID != nil {
		h, err := hashFrom(u.Sha)
		if err != nil {
			return "", "", err
		}
		if hex.EncodeToString(h.Sum(nil)) != data.SHA256 {
			return "", "", fail(409, "Telegram attachment content changed")
		}
	} else {
		id, err := uploadFile(q, u, file, data.SHA256, checkRoute)
		if err != nil {
			return "", "", err
		}
		u.ArtifactID = &id
	}
	if needsVoice {
		transcript, err = telegramTranscribe(q, route, item.update.ID, contract.Upload{
			File: file, Size: data.Bytes, Name: u.Name, MediaType: u.MediaType, Sha256: data.SHA256,
		}, check)
		if err != nil {
			return "", "", err
		}
	}
	return *u.ArtifactID, transcript, nil
}

func telegramTranscribe(q *Request, route tgMediaRoute, updateID string, audio contract.Upload, check func(*Request) error) (string, error) {
	ctx, a := q.ctx(), q.app
	var connection string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		cs, err := apiConnectionAll(q)
		if err != nil {
			return err
		}
		run := mintRun{DirectedBy: &route.Sender, ProjectID: &route.Project}
		for _, c := range cs {
			projectGrant := slices.Contains(c.Access.Projects, "*") ||
				(route.Project != "" && slices.Contains(c.Access.Projects, route.Project))
			if projectGrant && c.Provider == "openai" && c.Intake == "all" &&
				slices.Contains(c.Tools, "create_response") && runConnectionAllowed(q, c, run) {
				ok, err := q.db().ConnTakesCalls(q.ctx(), c.Name)
				if err != nil {
					return err
				}
				if ok {
					connection = c.Name
					break
				}
			}
		}
		return nil
	}); err != nil || connection == "" {
		return "", err
	}
	token, release, err := readTokenForPerson(ctx, a, connection, route.Project, route.Sender)
	if err != nil {
		return "", nil // audio still reaches the session when the model connection is unavailable
	}
	defer release()
	var claimed int64
	if err := a.store.Write(ctx, q, nil, func(q *Request) error {
		if err := check(q); err != nil {
			return err
		}
		_, err := unscoped(q, func() (bool, error) {
			var err error
			claimed, err = q.db().TelegramVoiceClaim(q.ctx(), updateID)
			return claimed != 0, err
		})
		return err
	}); err != nil || claimed == 0 {
		return "", err
	}
	// The claim commits before a paid call. A crash or unknown response leaves an unavailable transcript.
	const tool = "transcribe_audio"
	line := contract.GatewayUpload(ctx, gatewayTarget(token, false), connection, tool, nil, audio)
	grantRefused(connection, tool, line)
	if line.Outcome != contract.CallOutcomeOk {
		return "", nil
	}
	var out struct {
		Reply struct {
			Text string `json:"text"`
		} `json:"reply"`
	}
	if json.Unmarshal(line.Output, &out) != nil || strings.TrimSpace(out.Reply.Text) == "" {
		return "", nil
	}
	text := out.Reply.Text
	err = a.store.Write(ctx, nil, nil, func(q *Request) error {
		return q.db().TelegramVoiceRecord(q.ctx(), db.TelegramVoiceRecordParams{ID: updateID, Transcript: &text})
	})
	return text, err
}
