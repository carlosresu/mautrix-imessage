package bluebubbles

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-imessage/imessage"
)

const (
	// Ref: https://github.com/BlueBubblesApp/bluebubbles-server/blob/master/packages/server/src/server/events.ts
	NewMessage            string = "new-message"
	MessageSendError      string = "message-send-error"
	MessageUpdated        string = "updated-message"
	ParticipantRemoved    string = "participant-removed"
	ParticipantAdded      string = "participant-added"
	ParticipantLeft       string = "participant-left"
	GroupIconChanged      string = "group-icon-changed"
	GroupIconRemoved      string = "group-icon-removed"
	ChatReadStatusChanged string = "chat-read-status-changed"
	TypingIndicator       string = "typing-indicator"
	GroupNameChanged      string = "group-name-change"
	IMessageAliasRemoved  string = "imessage-alias-removed"

	defaultHTTPTimeout            = 30 * time.Second
	defaultProbeHTTPTimeout       = 5 * time.Second
	defaultReadReceiptTimeout     = 15 * time.Second
	defaultReadReceiptMaxQueueAge = 60 * time.Second
	readReceiptQueueSize          = 32
	maxReadReceiptResponseBytes   = 16 * 1024
	defaultSendHTTPTimeout        = 2 * time.Minute
	defaultMediaHTTPTimeout       = 2 * time.Minute
	defaultWSReadTimeout          = 90 * time.Second
	defaultWSWriteTimeout         = 15 * time.Second
	defaultWSHandshakeTimeout     = 15 * time.Second
	defaultReconnectBaseDelay     = 1 * time.Second
	defaultReconnectMaxDelay      = 60 * time.Second
	defaultContactRefreshInterval = 1 * time.Hour
	defaultPendingEditTTL         = 60 * time.Second
	defaultPendingGroupActionTTL  = 60 * time.Second
	defaultCatchUpExtraMargin     = 30 * time.Second
	defaultEditRetractLookback    = 20 * time.Minute
	defaultCatchUpChatScanWindow  = 24 * time.Hour
	defaultEditKVTTL              = 30 * 24 * time.Hour
	defaultEditKVCleanupInterval  = 24 * time.Hour
	defaultInflightOpTTL          = 10 * time.Minute
	// defaultRetractionTombstoneTTL bounds how long the highest successfully
	// completed retraction op ID is remembered per GUID, so a late ack for an
	// older (already evicted) edit can't re-mark the retracted message as edited.
	defaultRetractionTombstoneTTL = 24 * time.Hour
	kvEditedPrefix                = "bb_edit:"
	maxTrackedEditedMessages      = 10000
	maxTrackedInflightOps         = 10000
	// Set to the minimum upstream BlueBubbles Server version (e.g. "1.10.0") once
	// BlueBubblesApp/bluebubbles-server updates its /api/v1/message/react validator
	// to accept custom emoji reactions. Until then, outbound custom emoji reactions
	// remain opt-in via imessage.bluebubbles_custom_emoji_reactions.
	minCustomEmojiTapbacksServerVersion = ""
)

var _ imessage.API = (*blueBubbles)(nil)

type blueBubbles struct {
	bridge             imessage.Bridge
	log                zerolog.Logger
	ws                 *websocket.Conn
	wsMu               sync.Mutex
	wsWriteLock        sync.Mutex
	wsReadTimeout      atomic.Int64
	wsHandshakeTimeout time.Duration
	events             chan imessage.Event

	contactsRefreshLock    sync.Mutex
	contactsLock           sync.RWMutex
	contactsLastRefresh    time.Time
	contacts               []Contact
	contactRefreshInterval time.Duration

	editedLock       sync.Mutex
	lastEdited       map[string]int64
	inflightOps      map[string][]inflightMessageOp
	nextInflightOpID uint64
	inflightOpTTL    time.Duration
	inflightOpCap    int
	// retractedOps holds, per GUID, the highest op ID of a successfully
	// completed retraction. Bounded by retractionTombstoneTTL and inflightOpCap.
	retractedOps           map[string]retractionTombstone
	retractionTombstoneTTL time.Duration
	pendingEdits           map[string]pendingEdit
	pendingGroupNames      map[string]pendingGroupName

	httpClient      *http.Client
	probeHTTPClient *http.Client
	sendHTTPClient  *http.Client
	mediaHTTPClient *http.Client
	bbRequestLock   sync.Mutex

	readReceiptTimeout     time.Duration
	readReceiptMaxQueueAge time.Duration
	readReceiptMu          sync.Mutex
	readReceiptOrder       []string
	readReceiptPending     map[string]time.Time
	readReceiptNotify      chan struct{}

	serviceCacheLock       sync.RWMutex
	resolvedHandleServices map[string]string
	chatServices           map[string]string

	reconnectBaseDelay time.Duration
	reconnectMaxDelay  time.Duration

	ctxMu  sync.RWMutex
	ctx    context.Context
	cancel context.CancelFunc

	wsConnected    atomic.Bool
	connectedSince atomic.Int64
	disconnectedAt atomic.Int64
	lastEventAt    atomic.Int64
	reconnectCount atomic.Int64

	healthMu          sync.RWMutex
	serverInfo        ServerInfo
	hasServerInfo     bool
	lastDisconnectErr string
	lastCatchUpAt     time.Time
	lastCatchUpChats  int
	lastCatchUpMsgs   int
	lastCatchUpErr    string

	catchUpMu             sync.Mutex
	catchUpOverlap        time.Duration
	catchUpChatScanWindow time.Duration

	editKVTTL             time.Duration
	editKVCleanupInterval time.Duration

	usingPrivateAPI atomic.Bool
	// Outbound custom emoji tapbacks are gated off by default until upstream
	// BlueBubbles Server's /api/v1/message/react validator accepts custom emoji
	// (or explicitly enabled via imessage.bluebubbles_custom_emoji_reactions).
	// Inbound 2006/3006 custom emoji reactions remain active regardless of this flag.
	supportsCustomEmojiTapbacks atomic.Bool
}

func New(bridge imessage.Bridge) imessage.API {
	ctx, cancel := context.WithCancel(context.Background())
	bb := &blueBubbles{
		bridge: bridge,
		log:    bridge.GetZLog().With().Str("component", "bluebubbles").Logger(),

		wsHandshakeTimeout: defaultWSHandshakeTimeout,

		events: make(chan imessage.Event, 256),

		contactRefreshInterval: defaultContactRefreshInterval,
		lastEdited:             make(map[string]int64),
		inflightOps:            make(map[string][]inflightMessageOp),
		pendingEdits:           make(map[string]pendingEdit),
		pendingGroupNames:      make(map[string]pendingGroupName),

		httpClient:      &http.Client{Timeout: defaultHTTPTimeout},
		probeHTTPClient: &http.Client{Timeout: defaultProbeHTTPTimeout},
		sendHTTPClient:  &http.Client{Timeout: defaultSendHTTPTimeout},
		mediaHTTPClient: &http.Client{Timeout: defaultMediaHTTPTimeout},

		readReceiptTimeout:     defaultReadReceiptTimeout,
		readReceiptMaxQueueAge: defaultReadReceiptMaxQueueAge,
		readReceiptPending:     make(map[string]time.Time),
		readReceiptNotify:      make(chan struct{}, 1),

		resolvedHandleServices: make(map[string]string),
		chatServices:           make(map[string]string),

		reconnectBaseDelay:    defaultReconnectBaseDelay,
		reconnectMaxDelay:     defaultReconnectMaxDelay,
		catchUpChatScanWindow: defaultCatchUpChatScanWindow,
		editKVTTL:             defaultEditKVTTL,
		editKVCleanupInterval: defaultEditKVCleanupInterval,

		ctx:    ctx,
		cancel: cancel,
	}
	bb.wsReadTimeout.Store(int64(defaultWSReadTimeout))
	bb.supportsCustomEmojiTapbacks.Store(bb.customEmojiTapbacksConfigured())
	return bb
}

func (bb *blueBubbles) context() context.Context {
	bb.ctxMu.RLock()
	ctx := bb.ctx
	bb.ctxMu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// removeTempFile deletes a temp file the connector created, logging failures.
func (bb *blueBubbles) removeTempFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		bb.log.Warn().Err(err).Str("path", path).Msg("Failed to remove temp file")
	}
}

// stopped reports whether the connector has been stopped.
func (bb *blueBubbles) stopped() bool {
	return bb.context().Err() != nil
}

func (bb *blueBubbles) sendBridgeState(stateEvent, errCode, message string) {
	if bb.bridge == nil {
		return
	}
	bb.bridge.SendBridgeStatus(imessage.BridgeStatus{
		StateEvent: stateEvent,
		Error:      errCode,
		Message:    message,
		RemoteID:   bb.bridge.GetConnectorConfig().BlueBubblesURL,
	})
}

func (bb *blueBubbles) refreshPrivateAPI() {
	info, err := bb.fetchServerInfo()
	if err != nil {
		bb.log.Warn().Err(err).Bool("keepingPrivateAPI", bb.usingPrivateAPI.Load()).Msg("Failed to refresh BlueBubbles server info; keeping previous Private API state")
		return
	}
	bb.applyServerInfo(info)
}

func (bb *blueBubbles) customEmojiTapbacksConfigured() bool {
	return bb.bridge != nil && bb.bridge.GetConnectorConfig() != nil && bb.bridge.GetConnectorConfig().BlueBubblesCustomEmojiReactions
}

type semverVersion struct {
	core       [3]int
	prerelease []string
}

func parseSemver(version string) (semverVersion, bool) {
	v := strings.TrimSpace(version)
	v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V")
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	var prerelease []string
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		preStr := v[idx+1:]
		if preStr == "" {
			return semverVersion{}, false
		}
		prerelease = strings.Split(preStr, ".")
		for _, id := range prerelease {
			if id == "" {
				return semverVersion{}, false
			}
		}
		v = v[:idx]
	}
	if v == "" {
		return semverVersion{}, false
	}
	rawParts := strings.Split(v, ".")
	if len(rawParts) == 0 || len(rawParts) > 3 {
		return semverVersion{}, false
	}
	var out semverVersion
	out.prerelease = prerelease
	for i, part := range rawParts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return semverVersion{}, false
		}
		out.core[i] = n
	}
	return out, true
}

func compareSemverPrerelease(a, b []string) int {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	// Under SemVer 2.0.0, a normal release has higher precedence than a prerelease.
	if len(a) == 0 {
		return 1
	}
	if len(b) == 0 {
		return -1
	}
	limit := len(a)
	if len(b) < limit {
		limit = len(b)
	}
	for i := 0; i < limit; i++ {
		if a[i] == b[i] {
			continue
		}
		an, aErr := strconv.Atoi(a[i])
		bn, bErr := strconv.Atoi(b[i])
		switch {
		case aErr == nil && bErr == nil:
			if an > bn {
				return 1
			}
			return -1
		case aErr == nil:
			// Numeric identifiers always have lower precedence than non-numeric identifiers.
			return -1
		case bErr == nil:
			return 1
		case a[i] > b[i]:
			return 1
		default:
			return -1
		}
	}
	if len(a) > len(b) {
		return 1
	}
	if len(a) < len(b) {
		return -1
	}
	return 0
}

func serverVersionAtLeast(serverVersion, minVersion string) bool {
	if minVersion == "" {
		return false
	}
	got, ok := parseSemver(serverVersion)
	if !ok {
		return false
	}
	want, ok := parseSemver(minVersion)
	if !ok {
		return false
	}
	for i := 0; i < 3; i++ {
		if got.core[i] != want.core[i] {
			return got.core[i] > want.core[i]
		}
	}
	return compareSemverPrerelease(got.prerelease, want.prerelease) >= 0
}

func (bb *blueBubbles) applyServerInfo(info ServerInfo) {
	bb.healthMu.Lock()
	hadServerInfo := bb.hasServerInfo
	prevCaps := bb.capabilities(hadServerInfo)
	bb.usingPrivateAPI.Store(info.PrivateAPI)
	bb.supportsCustomEmojiTapbacks.Store(
		bb.customEmojiTapbacksConfigured() || serverVersionAtLeast(info.ServerVersion, minCustomEmojiTapbacksServerVersion),
	)
	bb.serverInfo = info
	bb.hasServerInfo = true
	newCaps := bb.capabilities(true)
	bb.healthMu.Unlock()

	if info.PrivateAPI && info.HelperConnected != nil && !*info.HelperConnected {
		bb.log.Warn().
			Str("serverVersion", info.ServerVersion).
			Str("osVersion", info.OSVersion).
			Msg("BlueBubbles reports Private API enabled, but helper_connected is false; Private API actions may fail until the helper reconnects to Messages.app")
	}
	if !hadServerInfo || newCaps != prevCaps {
		go bb.bridge.OnCapabilitiesChanged()
	}
}

func (bb *blueBubbles) Health() imessage.ConnectorHealth {
	health := imessage.ConnectorHealth{
		WSConnected:    bb.wsConnected.Load(),
		ReconnectCount: bb.reconnectCount.Load(),
	}
	if ts := bb.connectedSince.Load(); ts > 0 {
		health.ConnectedSince = time.Unix(0, ts)
	}
	if ts := bb.disconnectedAt.Load(); ts > 0 {
		health.DisconnectedSince = time.Unix(0, ts)
	}
	if ts := bb.lastEventAt.Load(); ts > 0 {
		health.LastEventAt = time.Unix(0, ts)
	}

	info, err := bb.fetchServerInfo()
	if err != nil {
		health.ServerInfoErr = err.Error()
	} else {
		bb.applyServerInfo(info)
	}

	bb.healthMu.RLock()
	if bb.hasServerInfo {
		health.ServerVersion = bb.serverInfo.ServerVersion
		health.OSVersion = bb.serverInfo.OSVersion
		health.ProxyService = bb.serverInfo.ProxyService
		health.PrivateAPI = bb.serverInfo.PrivateAPI
		if bb.serverInfo.HelperConnected != nil {
			v := *bb.serverInfo.HelperConnected
			health.HelperConnected = &v
		}
	} else {
		health.PrivateAPI = bb.usingPrivateAPI.Load()
	}
	health.LastDisconnectErr = bb.lastDisconnectErr
	health.LastCatchUpAt = bb.lastCatchUpAt
	health.LastCatchUpChats = bb.lastCatchUpChats
	health.LastCatchUpMsgs = bb.lastCatchUpMsgs
	health.LastCatchUpErr = bb.lastCatchUpErr
	bb.healthMu.RUnlock()

	return health
}

func (bb *blueBubbles) Start() error {
	bb.log.Trace().Msg("Start")

	bb.ctxMu.Lock()
	if bb.ctx == nil || bb.ctx.Err() != nil {
		bb.ctx, bb.cancel = context.WithCancel(context.Background())
	}
	bb.ctxMu.Unlock()

	// Preload some caches
	bb.refreshPrivateAPI()
	if err := bb.RefreshContactList(); err != nil {
		bb.log.Warn().Err(err).Msg("Failed to preload contact list from BlueBubbles")
	}

	ws, err := bb.connectToWebSocket()
	if err != nil {
		bb.wsConnected.Store(false)
		bb.disconnectedAt.Store(time.Now().UnixNano())
		bb.healthMu.Lock()
		bb.lastDisconnectErr = err.Error()
		bb.healthMu.Unlock()
		bb.sendBridgeState("TRANSIENT_DISCONNECT", "bb-connect-failed", err.Error())
		return err
	}
	bb.setWS(ws)
	bb.wsConnected.Store(true)
	bb.connectedSince.Store(time.Now().UnixNano())
	bb.disconnectedAt.Store(0)
	bb.healthMu.Lock()
	bb.lastDisconnectErr = ""
	bb.healthMu.Unlock()
	bb.sendBridgeState("CONNECTED", "", "")

	go bb.wsLoop()
	// Skip the connector's own hourly contact refresh ticker when bridge-level
	// PeriodicSync is enabled, since PeriodicSync already calls
	// RefreshContactList() and reconciles contact profiles on the same cadence.
	if !bb.bridge.IsPeriodicSyncEnabled() {
		go bb.contactRefreshLoop()
	}
	go bb.editKVCleanupLoop()
	go bb.readReceiptLoop()

	return nil
}

func (bb *blueBubbles) Stop() {
	bb.log.Trace().Msg("Stop")
	bb.ctxMu.RLock()
	cancel := bb.cancel
	bb.ctxMu.RUnlock()
	if cancel != nil {
		cancel()
	}
	bb.clearPendingReadReceipts()
	bb.stopListening()
}

var ErrNotImplemented = errors.New("not implemented")

func (bb *blueBubbles) Events() <-chan imessage.Event {
	return bb.events
}

func (bb *blueBubbles) fetchServerInfo() (ServerInfo, error) {
	var serverInfo ServerInfoResponse
	if err := bb.apiProbeGet("/api/v1/server/info", nil, &serverInfo); err != nil {
		return ServerInfo{}, err
	}
	return serverInfo.Data, nil
}

func numericOnly(s string) string {
	var result strings.Builder
	for _, char := range s {
		if unicode.IsDigit(char) {
			result.WriteRune(char)
		}
	}
	return result.String()
}

func (bb *blueBubbles) Capabilities() imessage.Capabilities {
	bb.healthMu.RLock()
	known := bb.hasServerInfo
	bb.healthMu.RUnlock()
	return bb.capabilities(known)
}

func (bb *blueBubbles) capabilities(known bool) imessage.Capabilities {
	privateAPI := bb.usingPrivateAPI.Load()
	return imessage.Capabilities{
		Known:               known,
		PrivateAPI:          privateAPI,
		CustomEmojiTapbacks: privateAPI && bb.supportsCustomEmojiTapbacks.Load(),
	}
}
