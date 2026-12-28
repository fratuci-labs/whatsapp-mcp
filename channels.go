package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type newsletterAPI interface {
	IsConnected() bool
	GetSubscribedNewsletters(ctx context.Context) ([]*types.NewsletterMetadata, error)
	GetNewsletterInfo(ctx context.Context, jid types.JID) (*types.NewsletterMetadata, error)
	GetNewsletterMessages(ctx context.Context, jid types.JID, params *whatsmeow.GetNewsletterMessagesParams) ([]*types.NewsletterMessage, error)
	SendMessage(ctx context.Context, to types.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
}

func (d *Daemon) newsletterClient() newsletterAPI {
	if d.newsAPI != nil {
		return d.newsAPI
	}
	if d.cli != nil {
		return d.cli
	}
	return nil
}

type ChannelsRequest struct {
	Query       string `json:"query,omitempty"`
	Role        string `json:"role,omitempty"`
	OnlyManaged bool   `json:"only_managed,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

type ChannelRecord struct {
	JID               string `json:"jid"`
	Name              string `json:"name"`
	Description       string `json:"description,omitempty"`
	Role              string `json:"role"`
	SubscriberCount   int    `json:"subscriber_count"`
	State             string `json:"state,omitempty"`
	VerificationState string `json:"verification_state,omitempty"`
	InviteCode        string `json:"invite_code,omitempty"`
	Muted             bool   `json:"muted,omitempty"`
	CreatedAt         string `json:"created_at,omitempty"`
}

func isNewsletterJID(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if jid, err := types.ParseJID(s); err == nil {
		return jid.Server == types.NewsletterServer
	}
	return strings.HasSuffix(strings.ToLower(s), "@"+types.NewsletterServer)
}

func normalizeChannelRole(role types.NewsletterRole) string {
	r := strings.ToUpper(strings.TrimSpace(string(role)))
	if r == "" {
		return "UNKNOWN"
	}
	return r
}

func isManagedChannelRole(role string) bool {
	switch strings.ToUpper(strings.TrimSpace(role)) {
	case "OWNER", "ADMIN":
		return true
	default:
		return false
	}
}

func canPublishToChannel(meta *types.NewsletterMetadata) bool {
	if meta == nil || meta.ViewerMeta == nil {
		return false
	}
	return isManagedChannelRole(string(meta.ViewerMeta.Role))
}

func newsletterMetaToRecord(meta *types.NewsletterMetadata) ChannelRecord {
	if meta == nil {
		return ChannelRecord{}
	}
	rec := ChannelRecord{
		JID:               meta.ID.ToNonAD().String(),
		Name:              strings.TrimSpace(meta.ThreadMeta.Name.Text),
		Description:       strings.TrimSpace(meta.ThreadMeta.Description.Text),
		Role:              "UNKNOWN",
		SubscriberCount:   meta.ThreadMeta.SubscriberCount,
		State:             strings.ToUpper(strings.TrimSpace(string(meta.State.Type))),
		VerificationState: strings.ToUpper(strings.TrimSpace(string(meta.ThreadMeta.VerificationState))),
		InviteCode:        strings.TrimSpace(meta.ThreadMeta.InviteCode),
	}
	if rec.Name == "" {
		rec.Name = rec.JID
	}
	if meta.ViewerMeta != nil {
		rec.Role = normalizeChannelRole(meta.ViewerMeta.Role)
		rec.Muted = meta.ViewerMeta.Mute == types.NewsletterMuteOn
	}
	if !meta.ThreadMeta.CreationTime.IsZero() {
		rec.CreatedAt = meta.ThreadMeta.CreationTime.Time.Local().Format("2006-01-02 15:04:05")
	}
	return rec
}

func filterChannels(channels []ChannelRecord, query, role string, onlyManaged bool, limit int) []ChannelRecord {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := strings.ToLower(strings.TrimSpace(query))
	wantRole := strings.ToUpper(strings.TrimSpace(role))

	out := make([]ChannelRecord, 0, len(channels))
	for _, ch := range channels {
		if onlyManaged && !isManagedChannelRole(ch.Role) {
			continue
		}
		if wantRole != "" && strings.ToUpper(strings.TrimSpace(ch.Role)) != wantRole {
			continue
		}
		if q != "" &&
			!strings.Contains(strings.ToLower(ch.JID), q) &&
			!strings.Contains(strings.ToLower(ch.Name), q) &&
			!strings.Contains(strings.ToLower(ch.Description), q) {
			continue
		}
		out = append(out, ch)
	}

	sort.SliceStable(out, func(i, j int) bool {
		ri := channelRoleRank(out[i].Role)
		rj := channelRoleRank(out[j].Role)
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})

	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func channelRoleRank(role string) int {
	switch strings.ToUpper(strings.TrimSpace(role)) {
	case "OWNER":
		return 0
	case "ADMIN":
		return 1
	case "SUBSCRIBER":
		return 2
	case "GUEST":
		return 3
	default:
		return 4
	}
}

func newsletterMessagesToRecords(
	channelJID, channelName string,
	raw []*types.NewsletterMessage,
	query string,
	afterTS, beforeTS int64,
	limit int,
) []MessageRecord {
	if limit <= 0 || limit > 200 {
		limit = 40
	}
	q := strings.ToLower(strings.TrimSpace(query))
	displayName := strings.TrimSpace(channelName)
	if displayName == "" {
		displayName = channelJID
	}

	records := make([]MessageRecord, 0, len(raw))
	for _, nm := range raw {
		if nm == nil {
			continue
		}
		ts := nm.Timestamp.Unix()
		if afterTS > 0 && ts < afterTS {
			continue
		}
		if beforeTS > 0 && ts > beforeTS {
			continue
		}

		msgID := strings.TrimSpace(string(nm.MessageID))
		if msgID == "" && nm.MessageServerID > 0 {
			msgID = strconv.Itoa(int(nm.MessageServerID))
		}

		msgType, text, replyToID, replyToSender, hasMedia, mimeType, fileName, skip := extractMessageFields(nm.Message)
		if skip {
			if nm.Type == "" {
				continue
			}
			msgType = strings.ToLower(strings.TrimSpace(nm.Type))
			if msgType == "" {
				msgType = "unknown"
			}
			text = fmt.Sprintf("[%s]", msgType)
		}

		if q != "" &&
			!strings.Contains(strings.ToLower(text), q) &&
			!strings.Contains(strings.ToLower(displayName), q) {
			continue
		}

		rec := MessageRecord{
			ID:             msgID,
			ServerID:       int(nm.MessageServerID),
			ChatJID:        channelJID,
			ChatName:       displayName,
			Timestamp:      ts,
			DateTime:       nm.Timestamp.Local().Format("2006-01-02 15:04:05"),
			SenderJID:      channelJID,
			SenderName:     displayName,
			IsFromMe:       false,
			Type:           msgType,
			Text:           text,
			ReplyToID:      replyToID,
			ReplyToSender:  replyToSender,
			HasMedia:       hasMedia,
			MimeType:       mimeType,
			FileName:       fileName,
			ViewsCount:     nm.ViewsCount,
			ForwardsCount:  nm.ForwardsCount,
			ReactionCounts: nm.ReactionCounts,
		}
		records = append(records, rec)
	}

	// Sort chronologically (oldest -> newest) for natural reading
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].Timestamp != records[j].Timestamp {
			return records[i].Timestamp < records[j].Timestamp
		}
		return records[i].ServerID < records[j].ServerID
	})

	if len(records) > limit {
		records = records[len(records)-limit:]
	}
	return records
}

func (d *Daemon) httpChannels(w http.ResponseWriter, r *http.Request) {
	var req ChannelsRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	nc := d.newsletterClient()
	if nc == nil || !nc.IsConnected() {
		writeError(w, http.StatusServiceUnavailable, "WhatsApp client is not connected")
		return
	}

	newsletters, err := nc.GetSubscribedNewsletters(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "GetSubscribedNewsletters: "+err.Error())
		return
	}

	all := make([]ChannelRecord, 0, len(newsletters))
	for _, meta := range newsletters {
		rec := newsletterMetaToRecord(meta)
		if rec.JID == "" {
			continue
		}
		if d.msgStore != nil {
			_ = d.msgStore.UpsertChat(rec.JID, rec.Name, false, 0)
		}
		all = append(all, rec)
	}

	filtered := filterChannels(all, req.Query, req.Role, req.OnlyManaged, req.Limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"channels": filtered,
		"total":    len(filtered),
	})
}

func (d *Daemon) fetchNewsletterMessages(ctx context.Context, req MessagesRequest) (map[string]any, int, error) {
	targetJID, err := types.ParseJID(strings.TrimSpace(req.ChatJID))
	if err != nil || targetJID.Server != types.NewsletterServer {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid channel JID: %q", req.ChatJID)
	}
	cleanJID := targetJID.ToNonAD().String()

	nc := d.newsletterClient()
	if nc == nil || !nc.IsConnected() {
		if d.msgStore != nil {
			msgs, err := d.msgStore.QueryMessages(cleanJID, req.Query, req.AfterTS, req.BeforeTS, req.Limit)
			if err != nil {
				return nil, http.StatusInternalServerError, err
			}
			return map[string]any{"messages": msgs, "cached": true}, http.StatusOK, nil
		}
		return nil, http.StatusServiceUnavailable, fmt.Errorf("WhatsApp client is not connected")
	}

	var channelRec *ChannelRecord
	channelName := cleanJID
	if info, err := nc.GetNewsletterInfo(ctx, targetJID); err == nil && info != nil {
		rec := newsletterMetaToRecord(info)
		channelRec = &rec
		if rec.Name != "" {
			channelName = rec.Name
		}
		if d.msgStore != nil {
			_ = d.msgStore.UpsertChat(cleanJID, channelName, false, 0)
		}
	}

	limit := req.Limit
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	fetchCount := limit
	if (req.Query != "" || req.AfterTS > 0 || req.BeforeTS > 0) && fetchCount < 100 {
		fetchCount = 100
	}

	params := &whatsmeow.GetNewsletterMessagesParams{
		Count:  fetchCount,
		Before: types.MessageServerID(req.BeforeServerID),
	}
	rawMsgs, err := nc.GetNewsletterMessages(ctx, targetJID, params)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("GetNewsletterMessages: %w", err)
	}

	// Cache fetched channel posts locally so wa_search_messages and wa_download_media can use them.
	if d.msgStore != nil {
		for _, nm := range rawMsgs {
			if nm == nil || nm.Message == nil {
				continue
			}
			msgID := strings.TrimSpace(string(nm.MessageID))
			if msgID == "" && nm.MessageServerID > 0 {
				msgID = strconv.Itoa(int(nm.MessageServerID))
			}
			if msgID == "" {
				continue
			}
			msgType, text, replyToID, replyToSender, hasMedia, mimeType, fileName, skip := extractMessageFields(nm.Message)
			if skip {
				continue
			}
			rawBytes, _ := proto.Marshal(nm.Message)
			_ = d.msgStore.UpsertMessage(
				cleanJID, msgID, nm.Timestamp.Unix(),
				cleanJID, "", channelName, false,
				msgType, text, replyToID, replyToSender,
				hasMedia, mimeType, fileName, rawBytes,
			)
		}
	}

	records := newsletterMessagesToRecords(cleanJID, channelName, rawMsgs, req.Query, req.AfterTS, req.BeforeTS, limit)
	resp := map[string]any{
		"messages": records,
	}
	if channelRec != nil {
		resp["channel"] = channelRec
	}
	return resp, http.StatusOK, nil
}
