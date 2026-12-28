package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const maxOutgoingMediaBytes = 100 << 20 // 100 MiB

type SendMediaRequest struct {
	ChatJID   string   `json:"chat_jid"`
	FilePath  string   `json:"file_path"`
	MediaType string   `json:"media_type,omitempty"` // "auto" (default), "image", "document", "audio", "video"
	Caption   string   `json:"caption,omitempty"`
	FileName  string   `json:"file_name,omitempty"`
	PTT       *bool    `json:"ptt,omitempty"`
	ReplyToID string   `json:"reply_to_id,omitempty"`
	Mentions  []string `json:"mentions,omitempty"`
}

type SendMediaResponse struct {
	ID        string `json:"id"`
	ServerID  int    `json:"server_id,omitempty"`
	ChatJID   string `json:"chat_jid"`
	MediaType string `json:"media_type"`
	MimeType  string `json:"mime_type"`
	FileName  string `json:"file_name,omitempty"`
	SizeBytes int    `json:"size_bytes"`
	Timestamp string `json:"timestamp"`
}

type mediaAPI interface {
	IsConnected() bool
	Upload(ctx context.Context, plaintext []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	UploadNewsletter(ctx context.Context, data []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	GetNewsletterInfo(ctx context.Context, jid types.JID) (*types.NewsletterMetadata, error)
	SendMessage(ctx context.Context, to types.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
}

func (d *Daemon) mediaClient() mediaAPI {
	if d.mediaAPI != nil {
		return d.mediaAPI
	}
	if d.cli != nil {
		return d.cli
	}
	return nil
}

func detectMediaKindAndMime(filePath, explicitType string, data []byte) (kind string, mimeType string, waType whatsmeow.MediaType, defaultPTT bool, err error) {
	ext := strings.ToLower(filepath.Ext(filePath))
	detectedMime := http.DetectContentType(data)

	switch ext {
	case ".jpg", ".jpeg":
		mimeType = "image/jpeg"
	case ".png":
		mimeType = "image/png"
	case ".webp":
		mimeType = "image/webp"
	case ".gif":
		mimeType = "image/gif"
	case ".ogg", ".opus", ".oga":
		mimeType = "audio/ogg; codecs=opus"
		defaultPTT = true
	case ".mp3":
		mimeType = "audio/mpeg"
	case ".m4a", ".aac":
		mimeType = "audio/mp4"
	case ".wav":
		mimeType = "audio/wav"
	case ".amr":
		mimeType = "audio/amr"
	case ".mp4", ".m4v":
		mimeType = "video/mp4"
	case ".mov":
		mimeType = "video/quicktime"
	case ".webm":
		mimeType = "video/webm"
	case ".3gp":
		mimeType = "video/3gpp"
	case ".pdf":
		mimeType = "application/pdf"
	case ".md":
		mimeType = "text/markdown; charset=utf-8"
	case ".txt", ".sql", ".log":
		mimeType = "text/plain; charset=utf-8"
	case ".json":
		mimeType = "application/json"
	case ".csv":
		mimeType = "text/csv; charset=utf-8"
	case ".xml":
		mimeType = "application/xml"
	case ".zip":
		mimeType = "application/zip"
	default:
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			mimeType = byExt
		} else {
			mimeType = detectedMime
		}
	}

	reqKind := strings.ToLower(strings.TrimSpace(explicitType))
	if reqKind == "" || reqKind == "auto" {
		switch {
		case ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".gif" ||
			(ext == "" && strings.HasPrefix(detectedMime, "image/")):
			reqKind = "image"
		case ext == ".ogg" || ext == ".opus" || ext == ".oga" || ext == ".mp3" || ext == ".m4a" || ext == ".aac" || ext == ".wav" || ext == ".amr" ||
			(ext == "" && strings.HasPrefix(detectedMime, "audio/")):
			reqKind = "audio"
		case ext == ".mp4" || ext == ".m4v" || ext == ".mov" || ext == ".webm" || ext == ".3gp" ||
			(ext == "" && strings.HasPrefix(detectedMime, "video/")):
			reqKind = "video"
		default:
			reqKind = "document"
		}
	}

	switch reqKind {
	case "image":
		if !strings.HasPrefix(mimeType, "image/") {
			if strings.HasPrefix(detectedMime, "image/") {
				mimeType = detectedMime
			} else {
				mimeType = "image/png"
			}
		}
		return "image", mimeType, whatsmeow.MediaImage, false, nil
	case "audio", "ptt":
		if reqKind == "ptt" {
			defaultPTT = true
		}
		if !strings.HasPrefix(mimeType, "audio/") {
			mimeType = "audio/ogg; codecs=opus"
			defaultPTT = true
		}
		return "audio", mimeType, whatsmeow.MediaAudio, defaultPTT, nil
	case "video":
		if !strings.HasPrefix(mimeType, "video/") {
			mimeType = "video/mp4"
		}
		return "video", mimeType, whatsmeow.MediaVideo, false, nil
	case "document", "file":
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		return "document", mimeType, whatsmeow.MediaDocument, false, nil
	default:
		return "", "", "", false, fmt.Errorf("unsupported media_type %q (use auto, image, document, audio, or video)", explicitType)
	}
}

func buildMediaProto(
	kind, mimeType, fileName, caption string,
	data []byte,
	up whatsmeow.UploadResponse,
	isNewsletter bool,
	ptt bool,
	ctxInfo *waE2E.ContextInfo,
) *waE2E.Message {
	now := time.Now().Unix()

	switch kind {
	case "image":
		imgMsg := &waE2E.ImageMessage{
			URL:        proto.String(up.URL),
			DirectPath: proto.String(up.DirectPath),
			Mimetype:   proto.String(mimeType),
			FileSHA256: up.FileSHA256,
			FileLength: proto.Uint64(up.FileLength),
		}
		if !isNewsletter {
			imgMsg.MediaKey = up.MediaKey
			imgMsg.FileEncSHA256 = up.FileEncSHA256
			imgMsg.MediaKeyTimestamp = proto.Int64(now)
			imgMsg.ContextInfo = ctxInfo
		}
		if caption != "" {
			imgMsg.Caption = proto.String(caption)
		}
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			imgMsg.Width = proto.Uint32(uint32(cfg.Width))
			imgMsg.Height = proto.Uint32(uint32(cfg.Height))
		}
		return &waE2E.Message{ImageMessage: imgMsg}

	case "audio":
		audMsg := &waE2E.AudioMessage{
			URL:        proto.String(up.URL),
			DirectPath: proto.String(up.DirectPath),
			Mimetype:   proto.String(mimeType),
			FileSHA256: up.FileSHA256,
			FileLength: proto.Uint64(up.FileLength),
			PTT:        proto.Bool(ptt),
		}
		if !isNewsletter {
			audMsg.MediaKey = up.MediaKey
			audMsg.FileEncSHA256 = up.FileEncSHA256
			audMsg.MediaKeyTimestamp = proto.Int64(now)
			audMsg.ContextInfo = ctxInfo
		}
		return &waE2E.Message{AudioMessage: audMsg}

	case "video":
		vidMsg := &waE2E.VideoMessage{
			URL:        proto.String(up.URL),
			DirectPath: proto.String(up.DirectPath),
			Mimetype:   proto.String(mimeType),
			FileSHA256: up.FileSHA256,
			FileLength: proto.Uint64(up.FileLength),
		}
		if !isNewsletter {
			vidMsg.MediaKey = up.MediaKey
			vidMsg.FileEncSHA256 = up.FileEncSHA256
			vidMsg.MediaKeyTimestamp = proto.Int64(now)
			vidMsg.ContextInfo = ctxInfo
		}
		if caption != "" {
			vidMsg.Caption = proto.String(caption)
		}
		return &waE2E.Message{VideoMessage: vidMsg}

	default: // document
		docMsg := &waE2E.DocumentMessage{
			URL:        proto.String(up.URL),
			DirectPath: proto.String(up.DirectPath),
			Mimetype:   proto.String(mimeType),
			Title:      proto.String(fileName),
			FileName:   proto.String(fileName),
			FileSHA256: up.FileSHA256,
			FileLength: proto.Uint64(up.FileLength),
		}
		if !isNewsletter {
			docMsg.MediaKey = up.MediaKey
			docMsg.FileEncSHA256 = up.FileEncSHA256
			docMsg.MediaKeyTimestamp = proto.Int64(now)
			docMsg.ContextInfo = ctxInfo
		}
		if caption != "" {
			docMsg.Caption = proto.String(caption)
		}
		return &waE2E.Message{DocumentMessage: docMsg}
	}
}

func (d *Daemon) httpSendMedia(w http.ResponseWriter, r *http.Request) {
	if d.cfg.ReadOnly {
		writeError(w, http.StatusForbidden, "sending media is disabled (WHATSAPP_MCP_READ_ONLY=true)")
		return
	}

	var req SendMediaRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.ChatJID = strings.TrimSpace(req.ChatJID)
	req.FilePath = strings.TrimSpace(req.FilePath)
	if req.ChatJID == "" || req.FilePath == "" {
		writeError(w, http.StatusBadRequest, "chat_jid and file_path are required")
		return
	}

	targetJID, err := types.ParseJID(req.ChatJID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid chat_jid: "+err.Error())
		return
	}

	fi, err := os.Stat(req.FilePath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "stat file_path: "+err.Error())
		return
	}
	if fi.IsDir() {
		writeError(w, http.StatusBadRequest, "file_path must point to a file, not a directory")
		return
	}
	if fi.Size() == 0 {
		writeError(w, http.StatusBadRequest, "file_path is empty (0 bytes)")
		return
	}
	if fi.Size() > maxOutgoingMediaBytes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("file exceeds maximum supported size of %d MiB", maxOutgoingMediaBytes>>20))
		return
	}

	data, err := os.ReadFile(req.FilePath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "read file_path: "+err.Error())
		return
	}

	kind, mimeType, waMediaType, defaultPTT, err := detectMediaKindAndMime(req.FilePath, req.MediaType, data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ptt := defaultPTT
	if req.PTT != nil {
		ptt = *req.PTT
	}

	fileName := strings.TrimSpace(req.FileName)
	if fileName == "" {
		fileName = filepath.Base(req.FilePath)
	}

	mc := d.mediaClient()
	if mc == nil || !mc.IsConnected() {
		writeError(w, http.StatusServiceUnavailable, "WhatsApp client is not connected")
		return
	}

	cleanChatJID := targetJID.ToNonAD().String()
	isNewsletter := targetJID.Server == types.NewsletterServer

	var up whatsmeow.UploadResponse
	var ctxInfo *waE2E.ContextInfo
	caption := req.Caption
	channelName := cleanChatJID

	if isNewsletter {
		if info, err := mc.GetNewsletterInfo(r.Context(), targetJID); err == nil && info != nil {
			if info.ViewerMeta != nil && !canPublishToChannel(info) {
				writeError(w, http.StatusForbidden, fmt.Sprintf("cannot publish media to channel %s: current account role is %s (OWNER or ADMIN required)", cleanChatJID, normalizeChannelRole(info.ViewerMeta.Role)))
				return
			}
			if name := strings.TrimSpace(info.ThreadMeta.Name.Text); name != "" {
				channelName = name
				if d.msgStore != nil {
					_ = d.msgStore.UpsertChat(cleanChatJID, name, false, 0)
				}
			}
		}
		up, err = mc.UploadNewsletter(r.Context(), data, waMediaType)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "UploadNewsletter: "+err.Error())
			return
		}
	} else {
		caption, ctxInfo = buildOutgoingContext(d.msgStore, cleanChatJID, req.Caption, req.ReplyToID, req.Mentions)
		up, err = mc.Upload(r.Context(), data, waMediaType)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Upload: "+err.Error())
			return
		}
	}

	waMsg := buildMediaProto(kind, mimeType, fileName, caption, data, up, isNewsletter, ptt, ctxInfo)

	var resp whatsmeow.SendResponse
	if isNewsletter {
		resp, err = mc.SendMessage(r.Context(), targetJID, waMsg, whatsmeow.SendRequestExtra{
			MediaHandle: up.Handle,
		})
	} else {
		resp, err = mc.SendMessage(r.Context(), targetJID, waMsg)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "SendMessage: "+err.Error())
		return
	}

	myJID := ""
	senderName := ""
	if d.cli != nil && d.cli.Store != nil && d.cli.Store.ID != nil {
		myJID = d.cli.Store.ID.ToNonAD().String()
		senderName = d.cli.Store.PushName
	}
	if isNewsletter && myJID == "" {
		myJID = cleanChatJID
		senderName = channelName
	}

	rawOut, _ := proto.Marshal(waMsg)
	if d.msgStore != nil {
		msgType, extractedText, replyToID, replyToSender, _, storedMime, storedFile, _ := extractMessageFields(waMsg)
		if msgType == "" {
			msgType = kind
		}
		if storedMime == "" {
			storedMime = mimeType
		}
		if storedFile == "" {
			storedFile = fileName
		}
		_ = d.msgStore.UpsertMessage(
			cleanChatJID, resp.ID, resp.Timestamp.Unix(),
			myJID, "", senderName, true,
			msgType, extractedText, replyToID, replyToSender,
			true, storedMime, storedFile, rawOut,
		)
	}

	writeJSON(w, http.StatusOK, SendMediaResponse{
		ID:        resp.ID,
		ServerID:  int(resp.ServerID),
		ChatJID:   cleanChatJID,
		MediaType: kind,
		MimeType:  mimeType,
		FileName:  fileName,
		SizeBytes: len(data),
		Timestamp: resp.Timestamp.Local().Format("2006-01-02 15:04:05"),
	})
}
