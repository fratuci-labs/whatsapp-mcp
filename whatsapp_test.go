package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	qrcode "github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestSQLStorePureGoUpgrade(t *testing.T) {
	tmp := t.TempDir()
	db, err := openSQLiteDB(filepath.Join(tmp, "session.db"))
	if err != nil {
		t.Fatalf("openSQLiteDB failed: %v", err)
	}
	defer db.Close()

	container := sqlstore.NewWithDB(db, "sqlite", waLog.Noop)
	ctx := context.Background()
	if err := container.Upgrade(ctx); err != nil {
		t.Fatalf("sqlstore.Upgrade with modernc.org/sqlite failed: %v", err)
	}
	dev, err := container.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("GetFirstDevice failed: %v", err)
	}
	if dev == nil {
		t.Fatal("expected non-nil device store")
	}
}

func TestMsgStoreLifecycleAndLIDResolution(t *testing.T) {
	tmp := t.TempDir()
	ms, err := NewMsgStore(filepath.Join(tmp, "messages.db"))
	if err != nil {
		t.Fatalf("NewMsgStore: %v", err)
	}
	defer ms.Close()

	// Empty slices should marshal as [] rather than null
	emptyChats, err := ms.QueryChats("", false, 10)
	if err != nil {
		t.Fatalf("QueryChats empty: %v", err)
	}
	if b, _ := json.Marshal(emptyChats); string(b) != "[]" {
		t.Fatalf("expected empty JSON array [], got %s", string(b))
	}

	// Upsert group and contacts with @lid <-> phone JID mapping
	groupJID := "120363000000000000@g.us"
	lidJID := "100000000000001@lid"
	phoneJID := "5511999999999@s.whatsapp.net"

	if err := ms.UpsertChat(groupJID, "Platform Architecture", true, 1700000000); err != nil {
		t.Fatalf("UpsertChat: %v", err)
	}
	if err := ms.UpsertContact(phoneJID, lidJID, "Ana", "Ana Silva"); err != nil {
		t.Fatalf("UpsertContact: %v", err)
	}

	raw, _ := proto.Marshal(&waE2E.Message{Conversation: proto.String("Deploy completed successfully")})
	// Ingest message sent from @lid without inline senderName to verify JOIN resolution
	if err := ms.UpsertMessage(
		groupJID, "MSG-001", 1700000100,
		lidJID, "", "",
		false, "text", "Deploy completed successfully", "", "",
		false, "", "", raw,
	); err != nil {
		t.Fatalf("UpsertMessage 1: %v", err)
	}
	if err := ms.UpsertMessage(
		groupJID, "MSG-002", 1700000200,
		phoneJID, lidJID, "Ana Silva",
		true, "text", "Metrics validated", "MSG-001", lidJID,
		false, "", "", raw,
	); err != nil {
		t.Fatalf("UpsertMessage 2: %v", err)
	}

	chatsCnt, msgsCnt, contactsCnt := ms.Stats()
	if chatsCnt != 1 || msgsCnt != 2 || contactsCnt != 2 {
		t.Fatalf("unexpected stats: chats=%d msgs=%d contacts=%d", chatsCnt, msgsCnt, contactsCnt)
	}

	// Chronological order check (oldest -> newest)
	msgs, err := ms.QueryMessages(groupJID, "", 0, 0, 10)
	if err != nil {
		t.Fatalf("QueryMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].ID != "MSG-001" || msgs[1].ID != "MSG-002" {
		t.Fatalf("unexpected message order: %+v", msgs)
	}
	if msgs[0].SenderName != "Ana Silva" {
		t.Fatalf("expected @lid sender name resolved to 'Ana Silva', got %q", msgs[0].SenderName)
	}

	// Search by resolved contact name even when m.sender_name was empty on MSG-001
	bySender, err := ms.QueryMessages("", "ana silva", 0, 0, 10)
	if err != nil {
		t.Fatalf("QueryMessages by sender: %v", err)
	}
	if len(bySender) != 2 {
		t.Fatalf("expected 2 messages matching resolved sender name, got %d", len(bySender))
	}

	// Verify raw proto lookup
	foundChat, sender, _, _, gotProto, err := ms.GetMessageRaw("", "MSG-001")
	if err != nil {
		t.Fatalf("GetMessageRaw: %v", err)
	}
	if foundChat != groupJID || sender != lidJID || len(gotProto) == 0 {
		t.Fatalf("unexpected GetMessageRaw result: chat=%s sender=%s len=%d", foundChat, sender, len(gotProto))
	}
}

func TestExtractMessageFieldsAndOutgoingMentions(t *testing.T) {
	tmp := t.TempDir()
	ms, err := NewMsgStore(filepath.Join(tmp, "messages.db"))
	if err != nil {
		t.Fatalf("NewMsgStore: %v", err)
	}
	defer ms.Close()

	origMsg := &waE2E.Message{Conversation: proto.String("Original alert")}
	origBytes, _ := proto.Marshal(origMsg)
	_ = ms.UpsertMessage(
		"120363000000000000@g.us", "ORIG-1", 1700000000,
		"100000000000001@lid", "", "Carlos", false,
		"text", "Original alert", "", "", false, "", "", origBytes,
	)

	// Unwrap edited message protocol wrapper
	edited := &waE2E.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			EditedMessage: &waE2E.Message{
				Conversation: proto.String("Updated alert"),
			},
		},
	}
	mType, txt, _, _, _, _, _, skip := extractMessageFields(edited)
	if skip || mType != "text" || txt != "Updated alert" {
		t.Fatalf("edited unwrap failed: skip=%v type=%s txt=%q", skip, mType, txt)
	}

	// Outgoing mention normalization + native quote ContextInfo
	formattedText, ctxInfo := buildOutgoingContext(
		ms,
		"120363000000000000@g.us",
		"Hi @100000000000001@lid please review",
		"ORIG-1",
		[]string{"100000000000001@lid", "5511988887777@s.whatsapp.net"},
	)
	if ctxInfo == nil {
		t.Fatal("expected non-nil ContextInfo")
	}
	if ctxInfo.GetStanzaID() != "ORIG-1" || ctxInfo.GetParticipant() != "100000000000001@lid" {
		t.Fatalf("unexpected quote stanza/participant: %+v", ctxInfo)
	}
	if strings.Contains(formattedText, "@lid") {
		t.Fatalf("expected @lid suffix stripped from visible @tag, got %q", formattedText)
	}
	if !strings.Contains(formattedText, "@100000000000001") || !strings.Contains(formattedText, "@5511988887777") {
		t.Fatalf("expected both @tags in text, got %q", formattedText)
	}
	if len(ctxInfo.MentionedJID) != 2 {
		t.Fatalf("expected 2 MentionedJID entries, got %v", ctxInfo.MentionedJID)
	}
}

func TestDaemonIPCAuthAndReadOnlyEnforcement(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	listener, ep, cleanup, err := listenDaemonIPC(dataDir)
	if err != nil {
		t.Fatalf("listenDaemonIPC: %v", err)
	}
	defer cleanup()

	cfg := Config{
		BaseDir:        tmp,
		DataDir:        dataDir,
		MediaDir:       filepath.Join(tmp, "media"),
		ReadOnly:       true,
		LogLevel:       "WARN",
		RequestTimeout: 5 * time.Second,
	}
	d := &Daemon{cfg: cfg}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version})
	})
	mux.HandleFunc("/send", d.httpSend)

	srv := &http.Server{Handler: authMiddleware(ep.Token, mux)}
	go func() { _ = srv.Serve(listener) }()
	defer srv.Shutdown(context.Background())

	dc := newDaemonClient(cfg)
	if !dc.isRunning() {
		t.Fatal("expected daemonClient.isRunning() == true")
	}

	// Tampered token must be rejected with 401
	badEP := ep
	badEP.Token = strings.Repeat("0", 64)
	if err := dc.doWithEndpoint(context.Background(), badEP, http.MethodGet, "/health", nil, nil); err == nil {
		t.Fatal("expected unauthorized error with invalid Bearer token")
	}

	// ReadOnly mode must reject /send with forbidden error
	err = dc.doWithEndpoint(context.Background(), ep, http.MethodPost, "/send", SendRequest{
		ChatJID: "5511999999999@s.whatsapp.net",
		Text:    "blocked",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "WHATSAPP_MCP_READ_ONLY") {
		t.Fatalf("expected read-only rejection error, got %v", err)
	}
}

func TestAuthResultEmbedsInlinePNGAndConfigEnv(t *testing.T) {
	tmp := t.TempDir()
	qrFile := filepath.Join(tmp, "qr.png")
	if err := qrcode.WriteFile("test-qr-payload", qrcode.Medium, 256, qrFile); err != nil {
		t.Fatalf("WriteFile QR: %v", err)
	}

	res, _, err := authResultWithQR(AuthResponse{
		Status:    "scan_qr",
		QRPngPath: qrFile,
		QRCode:    "secret-raw-code",
	})
	if err != nil {
		t.Fatalf("authResultWithQR: %v", err)
	}
	if len(res.Content) != 2 {
		t.Fatalf("expected 2 MCP content blocks (TextContent + ImageContent), got %d", len(res.Content))
	}
	img, ok := res.Content[1].(*mcp.ImageContent)
	if !ok || img.MIMEType != "image/png" || len(img.Data) == 0 {
		t.Fatalf("expected valid image/png ImageContent, got %#v", res.Content[1])
	}

	t.Setenv("WHATSAPP_MCP_HOME", tmp)
	t.Setenv("WHATSAPP_MCP_READ_ONLY", "true")
	t.Setenv("WHATSAPP_MCP_LOG_LEVEL", "debug")
	t.Setenv("WHATSAPP_MCP_REQUEST_TIMEOUT", "60")

	cfg := loadConfig()
	if cfg.BaseDir != tmp || !cfg.ReadOnly || cfg.LogLevel != "DEBUG" || cfg.RequestTimeout != 60*time.Second {
		t.Fatalf("unexpected config from env: %+v", cfg)
	}
}

type fakeNewsletterClient struct {
	connected   bool
	newsletters []*types.NewsletterMetadata
	infoByJID   map[string]*types.NewsletterMetadata
	msgsByJID   map[string][]*types.NewsletterMessage
	lastParams  *whatsmeow.GetNewsletterMessagesParams
	sentTo      types.JID
	sentMsg     *waE2E.Message
}

func (f *fakeNewsletterClient) IsConnected() bool { return f.connected }

func (f *fakeNewsletterClient) GetSubscribedNewsletters(_ context.Context) ([]*types.NewsletterMetadata, error) {
	return f.newsletters, nil
}

func (f *fakeNewsletterClient) GetNewsletterInfo(_ context.Context, jid types.JID) (*types.NewsletterMetadata, error) {
	if m, ok := f.infoByJID[jid.ToNonAD().String()]; ok {
		return m, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeNewsletterClient) GetNewsletterMessages(_ context.Context, jid types.JID, params *whatsmeow.GetNewsletterMessagesParams) ([]*types.NewsletterMessage, error) {
	f.lastParams = params
	return f.msgsByJID[jid.ToNonAD().String()], nil
}

func (f *fakeNewsletterClient) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.sentTo = to
	f.sentMsg = msg
	return whatsmeow.SendResponse{
		ID:        "CHAN-OUT-1",
		ServerID:  42,
		Timestamp: time.Unix(1700001000, 0),
		Chat:      to,
	}, nil
}

func TestChannelsListReadPublishAndReadOnly(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ms, err := NewMsgStore(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("NewMsgStore: %v", err)
	}
	defer ms.Close()

	ownerJID := types.NewJID("120363000000000101", types.NewsletterServer)
	subJID := types.NewJID("120363000000000202", types.NewsletterServer)

	ownerMeta := &types.NewsletterMetadata{
		ID:    ownerJID,
		State: types.WrappedNewsletterState{Type: types.NewsletterStateActive},
		ThreadMeta: types.NewsletterThreadMetadata{
			Name:            types.NewsletterText{Text: "Release Announcements"},
			Description:     types.NewsletterText{Text: "Official updates"},
			SubscriberCount: 1250,
			InviteCode:      "abc123",
		},
		ViewerMeta: &types.NewsletterViewerMetadata{
			Role: types.NewsletterRoleOwner,
			Mute: types.NewsletterMuteOff,
		},
	}
	subMeta := &types.NewsletterMetadata{
		ID:    subJID,
		State: types.WrappedNewsletterState{Type: types.NewsletterStateActive},
		ThreadMeta: types.NewsletterThreadMetadata{
			Name:            types.NewsletterText{Text: "Tech News Daily"},
			Description:     types.NewsletterText{Text: "Industry digest"},
			SubscriberCount: 9000,
		},
		ViewerMeta: &types.NewsletterViewerMetadata{
			Role: types.NewsletterRoleSubscriber,
			Mute: types.NewsletterMuteOn,
		},
	}

	fake := &fakeNewsletterClient{
		connected:   true,
		newsletters: []*types.NewsletterMetadata{subMeta, ownerMeta},
		infoByJID: map[string]*types.NewsletterMetadata{
			ownerJID.String(): ownerMeta,
			subJID.String():   subMeta,
		},
		msgsByJID: map[string][]*types.NewsletterMessage{
			ownerJID.String(): {
				{
					MessageServerID: 12,
					MessageID:       "",
					Type:            "text",
					Timestamp:       time.Unix(1700000200, 0),
					ViewsCount:      480,
					ForwardsCount:   14,
					ReactionCounts:  map[string]int{"🚀": 25},
					Message:         &waE2E.Message{Conversation: proto.String("v1.1.0 is live")},
				},
				{
					MessageServerID: 11,
					MessageID:       "POST-11",
					Type:            "text",
					Timestamp:       time.Unix(1700000100, 0),
					ViewsCount:      320,
					Message:         &waE2E.Message{Conversation: proto.String("Maintenance window")},
				},
			},
		},
	}

	listener, ep, cleanup, err := listenDaemonIPC(dataDir)
	if err != nil {
		t.Fatalf("listenDaemonIPC: %v", err)
	}
	defer cleanup()

	cfg := Config{
		BaseDir:        tmp,
		DataDir:        dataDir,
		MediaDir:       filepath.Join(tmp, "media"),
		ReadOnly:       false,
		LogLevel:       "WARN",
		RequestTimeout: 5 * time.Second,
	}
	d := &Daemon{cfg: cfg, newsAPI: fake, msgStore: ms}

	mux := http.NewServeMux()
	mux.HandleFunc("/channels", d.httpChannels)
	mux.HandleFunc("/messages", d.httpMessages)
	mux.HandleFunc("/send", d.httpSend)

	srv := &http.Server{Handler: authMiddleware(ep.Token, mux)}
	go func() { _ = srv.Serve(listener) }()
	defer srv.Shutdown(context.Background())

	dc := newDaemonClient(cfg)
	ctx := context.Background()

	// 1. List all channels sorted by role (OWNER first, then SUBSCRIBER)
	var listOut struct {
		Channels []ChannelRecord `json:"channels"`
		Total    int             `json:"total"`
	}
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/channels", ChannelsRequest{}, &listOut); err != nil {
		t.Fatalf("/channels failed: %v", err)
	}
	if listOut.Total != 2 || len(listOut.Channels) != 2 {
		t.Fatalf("expected 2 channels, got %+v", listOut)
	}
	if listOut.Channels[0].Role != "OWNER" || listOut.Channels[0].JID != ownerJID.String() {
		t.Fatalf("expected OWNER channel first, got %+v", listOut.Channels[0])
	}
	if listOut.Channels[1].Role != "SUBSCRIBER" || !listOut.Channels[1].Muted {
		t.Fatalf("expected muted SUBSCRIBER channel second, got %+v", listOut.Channels[1])
	}

	// 2. Filter only_managed=true
	var managedOut struct {
		Channels []ChannelRecord `json:"channels"`
	}
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/channels", ChannelsRequest{OnlyManaged: true}, &managedOut); err != nil {
		t.Fatalf("/channels only_managed failed: %v", err)
	}
	if len(managedOut.Channels) != 1 || managedOut.Channels[0].Name != "Release Announcements" {
		t.Fatalf("unexpected managed channels: %+v", managedOut.Channels)
	}

	// 3. Read channel posts via /messages (@newsletter auto-detection)
	var readOut struct {
		Channel  *ChannelRecord  `json:"channel"`
		Messages []MessageRecord `json:"messages"`
	}
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/messages", MessagesRequest{
		ChatJID:        ownerJID.String(),
		BeforeServerID: 20,
		Limit:          10,
	}, &readOut); err != nil {
		t.Fatalf("/messages for channel failed: %v", err)
	}
	if fake.lastParams == nil || fake.lastParams.Before != 20 || fake.lastParams.Count != 10 {
		t.Fatalf("unexpected GetNewsletterMessagesParams: %+v", fake.lastParams)
	}
	if readOut.Channel == nil || readOut.Channel.SubscriberCount != 1250 {
		t.Fatalf("expected channel metadata in response, got %+v", readOut.Channel)
	}
	if len(readOut.Messages) != 2 {
		t.Fatalf("expected 2 channel messages, got %d", len(readOut.Messages))
	}
	// Chronological order: server_id 11 first, then 12 (with fallback ID "12")
	if readOut.Messages[0].ID != "POST-11" || readOut.Messages[1].ID != "12" || readOut.Messages[1].ViewsCount != 480 || readOut.Messages[1].ReactionCounts["🚀"] != 25 {
		t.Fatalf("unexpected channel messages: %+v", readOut.Messages)
	}

	// Cached posts should also be searchable in local SQLite
	cached, err := ms.QueryMessages(ownerJID.String(), "v1.1.0", 0, 0, 10)
	if err != nil || len(cached) != 1 {
		t.Fatalf("expected cached channel message searchable via SQLite, got len=%d err=%v", len(cached), err)
	}

	// 4. Publishing to a SUBSCRIBER-only channel must be rejected with 403
	err = dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send", SendRequest{
		ChatJID: subJID.String(),
		Text:    "unauthorized post",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "OWNER or ADMIN required") {
		t.Fatalf("expected role forbidden error for SUBSCRIBER channel, got %v", err)
	}

	// 5. Publishing to an OWNER channel succeeds and returns ServerID
	var sendOut SendResponse
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send", SendRequest{
		ChatJID: ownerJID.String(),
		Text:    "Hello subscribers!",
	}, &sendOut); err != nil {
		t.Fatalf("publish to OWNER channel failed: %v", err)
	}
	if sendOut.ID != "CHAN-OUT-1" || sendOut.ServerID != 42 || fake.sentMsg.GetConversation() != "Hello subscribers!" {
		t.Fatalf("unexpected channel publish response: %+v msg=%+v", sendOut, fake.sentMsg)
	}

	// 6. ReadOnly mode must block channel publishing with HTTP 403
	d.cfg.ReadOnly = true
	err = dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send", SendRequest{
		ChatJID: ownerJID.String(),
		Text:    "blocked in read-only",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "WHATSAPP_MCP_READ_ONLY") {
		t.Fatalf("expected read-only rejection for channel publish, got %v", err)
	}
}

type fakeMediaClient struct {
	connected           bool
	infoByJID           map[string]*types.NewsletterMetadata
	uploadCalls         int
	uploadChannelCalls  int
	lastUploadMediaType whatsmeow.MediaType
	lastSentTo          types.JID
	lastSentMsg         *waE2E.Message
	lastExtra           []whatsmeow.SendRequestExtra
}

func (f *fakeMediaClient) IsConnected() bool { return f.connected }

func (f *fakeMediaClient) Upload(_ context.Context, plaintext []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	f.uploadCalls++
	f.lastUploadMediaType = appInfo
	return whatsmeow.UploadResponse{
		URL:           "https://mmg.whatsapp.net/encrypted/media",
		DirectPath:    "/v/t62/encrypted",
		MediaKey:      []byte("0123456789abcdef0123456789abcdef"),
		FileEncSHA256: []byte("enc-sha-256"),
		FileSHA256:    []byte("plain-sha-256"),
		FileLength:    uint64(len(plaintext)),
	}, nil
}

func (f *fakeMediaClient) UploadNewsletter(_ context.Context, data []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	f.uploadChannelCalls++
	f.lastUploadMediaType = appInfo
	return whatsmeow.UploadResponse{
		URL:        "https://mmg.whatsapp.net/newsletter/media",
		DirectPath: "/o1/v/t24/newsletter",
		Handle:     "newsletter-media-handle-123",
		FileSHA256: []byte("plain-sha-256"),
		FileLength: uint64(len(data)),
	}, nil
}

func (f *fakeMediaClient) GetNewsletterInfo(_ context.Context, jid types.JID) (*types.NewsletterMetadata, error) {
	if m, ok := f.infoByJID[jid.ToNonAD().String()]; ok {
		return m, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeMediaClient) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.lastSentTo = to
	f.lastSentMsg = msg
	f.lastExtra = extra
	serverID := 0
	if to.Server == types.NewsletterServer {
		serverID = 99
	}
	return whatsmeow.SendResponse{
		ID:        "MEDIA-OUT-1",
		ServerID:  serverID,
		Timestamp: time.Unix(1700002000, 0),
		Chat:      to,
	}, nil
}

func TestSendMediaChatsChannelsAndReadOnly(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ms, err := NewMsgStore(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("NewMsgStore: %v", err)
	}
	defer ms.Close()

	// Create sample local media files (valid PNG, PDF, OGG, MP4)
	pngPath := filepath.Join(tmp, "sample.png")
	if err := qrcode.WriteFile("whatsapp-mcp-media-test", qrcode.Medium, 128, pngPath); err != nil {
		t.Fatalf("WriteFile sample.png: %v", err)
	}
	pdfPath := filepath.Join(tmp, "report.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n%test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oggPath := filepath.Join(tmp, "voice.ogg")
	if err := os.WriteFile(oggPath, []byte("OggS\x00\x02fake-opus-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	mp4Path := filepath.Join(tmp, "clip.mp4")
	if err := os.WriteFile(mp4Path, []byte("\x00\x00\x00\x18ftypmp42fake-video"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify auto-detection and explicit override
	kind, mimeType, waType, ptt, err := detectMediaKindAndMime(oggPath, "", []byte("OggS"))
	if err != nil || kind != "audio" || mimeType != "audio/ogg; codecs=opus" || waType != whatsmeow.MediaAudio || !ptt {
		t.Fatalf("unexpected ogg detection: kind=%s mime=%s wa=%s ptt=%v err=%v", kind, mimeType, waType, ptt, err)
	}
	kind, mimeType, waType, _, err = detectMediaKindAndMime(pngPath, "document", []byte("png"))
	if err != nil || kind != "document" || mimeType != "image/png" || waType != whatsmeow.MediaDocument {
		t.Fatalf("unexpected explicit document override: kind=%s mime=%s wa=%s err=%v", kind, mimeType, waType, err)
	}
	kind, mimeType, waType, _, err = detectMediaKindAndMime(mp4Path, "auto", []byte("mp4"))
	if err != nil || kind != "video" || mimeType != "video/mp4" || waType != whatsmeow.MediaVideo {
		t.Fatalf("unexpected mp4 detection: kind=%s mime=%s wa=%s err=%v", kind, mimeType, waType, err)
	}

	ownerJID := types.NewJID("120363000000000101", types.NewsletterServer)
	subJID := types.NewJID("120363000000000202", types.NewsletterServer)
	groupJID := "120363000000000000@g.us"

	fake := &fakeMediaClient{
		connected: true,
		infoByJID: map[string]*types.NewsletterMetadata{
			ownerJID.String(): {
				ID:         ownerJID,
				ThreadMeta: types.NewsletterThreadMetadata{Name: types.NewsletterText{Text: "Teste"}},
				ViewerMeta: &types.NewsletterViewerMetadata{Role: types.NewsletterRoleOwner},
			},
			subJID.String(): {
				ID:         subJID,
				ThreadMeta: types.NewsletterThreadMetadata{Name: types.NewsletterText{Text: "Read Only Channel"}},
				ViewerMeta: &types.NewsletterViewerMetadata{Role: types.NewsletterRoleSubscriber},
			},
		},
	}

	listener, ep, cleanup, err := listenDaemonIPC(dataDir)
	if err != nil {
		t.Fatalf("listenDaemonIPC: %v", err)
	}
	defer cleanup()

	cfg := Config{
		BaseDir:        tmp,
		DataDir:        dataDir,
		MediaDir:       filepath.Join(tmp, "media"),
		ReadOnly:       false,
		LogLevel:       "WARN",
		RequestTimeout: 5 * time.Second,
	}
	d := &Daemon{cfg: cfg, mediaAPI: fake, msgStore: ms}

	mux := http.NewServeMux()
	mux.HandleFunc("/send-media", d.httpSendMedia)

	srv := &http.Server{Handler: authMiddleware(ep.Token, mux)}
	go func() { _ = srv.Serve(listener) }()
	defer srv.Shutdown(context.Background())

	dc := newDaemonClient(cfg)
	ctx := context.Background()

	// 1. Send image to group (encrypted cli.Upload + dimensions + @lid mention)
	var groupOut SendMediaResponse
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send-media", SendMediaRequest{
		ChatJID:  groupJID,
		FilePath: pngPath,
		Caption:  "Architecture diagram @100000000000001@lid",
		Mentions: []string{"100000000000001@lid"},
	}, &groupOut); err != nil {
		t.Fatalf("send image to group failed: %v", err)
	}
	if fake.uploadCalls != 1 || fake.uploadChannelCalls != 0 || fake.lastUploadMediaType != whatsmeow.MediaImage {
		t.Fatalf("expected encrypted MediaImage upload, got calls=%d ch=%d type=%s", fake.uploadCalls, fake.uploadChannelCalls, fake.lastUploadMediaType)
	}
	imgMsg := fake.lastSentMsg.GetImageMessage()
	if imgMsg == nil || len(imgMsg.MediaKey) == 0 || len(imgMsg.FileEncSHA256) == 0 || imgMsg.GetWidth() != 128 || imgMsg.GetHeight() != 128 {
		t.Fatalf("unexpected group ImageMessage: %+v", imgMsg)
	}
	if imgMsg.GetContextInfo() == nil || len(imgMsg.GetContextInfo().MentionedJID) != 1 || strings.Contains(imgMsg.GetCaption(), "@lid") {
		t.Fatalf("expected normalized caption mention in group ImageMessage, got caption=%q ctx=%+v", imgMsg.GetCaption(), imgMsg.GetContextInfo())
	}

	// 2. Publish image to OWNER channel (unencrypted UploadNewsletter + MediaHandle, no MediaKey)
	var chanImgOut SendMediaResponse
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send-media", SendMediaRequest{
		ChatJID:  ownerJID.String(),
		FilePath: pngPath,
		Caption:  "Channel banner",
	}, &chanImgOut); err != nil {
		t.Fatalf("publish image to channel failed: %v", err)
	}
	if fake.uploadChannelCalls != 1 || chanImgOut.ServerID != 99 || chanImgOut.MediaType != "image" {
		t.Fatalf("unexpected channel image response: %+v chCalls=%d", chanImgOut, fake.uploadChannelCalls)
	}
	chImg := fake.lastSentMsg.GetImageMessage()
	if chImg == nil || len(chImg.MediaKey) != 0 || len(chImg.FileEncSHA256) != 0 {
		t.Fatalf("channel ImageMessage must not include MediaKey/FileEncSHA256: %+v", chImg)
	}
	if len(fake.lastExtra) != 1 || fake.lastExtra[0].MediaHandle != "newsletter-media-handle-123" {
		t.Fatalf("expected SendRequestExtra.MediaHandle for channel upload, got %+v", fake.lastExtra)
	}

	// 3. Publish PDF document and OGG PTT audio to OWNER channel
	var chanDocOut SendMediaResponse
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send-media", SendMediaRequest{
		ChatJID:  ownerJID.String(),
		FilePath: pdfPath,
		Caption:  "Monthly report",
	}, &chanDocOut); err != nil {
		t.Fatalf("publish document to channel failed: %v", err)
	}
	if chanDocOut.MediaType != "document" || chanDocOut.MimeType != "application/pdf" || fake.lastSentMsg.GetDocumentMessage().GetFileName() != "report.pdf" {
		t.Fatalf("unexpected channel document response: %+v", chanDocOut)
	}

	var chanAudOut SendMediaResponse
	if err := dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send-media", SendMediaRequest{
		ChatJID:  ownerJID.String(),
		FilePath: oggPath,
	}, &chanAudOut); err != nil {
		t.Fatalf("publish audio to channel failed: %v", err)
	}
	if chanAudOut.MediaType != "audio" || !fake.lastSentMsg.GetAudioMessage().GetPTT() {
		t.Fatalf("expected PTT audio message, got out=%+v msg=%+v", chanAudOut, fake.lastSentMsg.GetAudioMessage())
	}

	// 4. Publishing media to SUBSCRIBER channel must be rejected with 403
	err = dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send-media", SendMediaRequest{
		ChatJID:  subJID.String(),
		FilePath: pngPath,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "OWNER or ADMIN required") {
		t.Fatalf("expected role forbidden error for SUBSCRIBER channel media, got %v", err)
	}

	// 5. Missing file must return 400
	err = dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send-media", SendMediaRequest{
		ChatJID:  groupJID,
		FilePath: filepath.Join(tmp, "does-not-exist.png"),
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "stat file_path") {
		t.Fatalf("expected missing file error, got %v", err)
	}

	// 6. ReadOnly mode must reject /send-media with HTTP 403
	d.cfg.ReadOnly = true
	err = dc.doWithEndpoint(ctx, ep, http.MethodPost, "/send-media", SendMediaRequest{
		ChatJID:  ownerJID.String(),
		FilePath: pngPath,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "WHATSAPP_MCP_READ_ONLY") {
		t.Fatalf("expected read-only rejection for /send-media, got %v", err)
	}
}
