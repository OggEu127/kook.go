package kook

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultWebhookDedupTTL = 10 * time.Minute
	defaultWebhookLease    = 30 * time.Second
	defaultWebhookDedupMax = 10000
	defaultWebhookMaxBody  = 1 << 20
	defaultWebhookMaxData  = 8 << 20
	defaultWebhookQueue    = 256
	defaultWebhookWorkers  = 1
)

var (
	ErrWebhookVerifyToken     = errors.New("webhook verify_token不匹配")
	ErrWebhookBodyTooLarge    = errors.New("Webhook请求体超过限制")
	ErrWebhookQueueFull       = errors.New("Webhook事件队列已满")
	ErrWebhookEventInFlight   = errors.New("Webhook事件正在处理中")
	ErrWebhookDedupCapacity   = errors.New("Webhook去重器容量已满")
	ErrWebhookReservationLost = errors.New("Webhook去重预留已失效")
	ErrWebhookClosed          = errors.New("Webhook处理器已关闭")
)

// WebhookAckMode 控制何时向KOOK确认事件。
type WebhookAckMode int

const (
	// WebhookAckAfterDispatch 是安全默认值：处理器全部返回且去重状态提交后才响应200。
	WebhookAckAfterDispatch WebhookAckMode = iota
	// WebhookAckAfterEnqueue 在事件进入内存队列后立即响应200，适合调用方另有持久化保证的场景。
	WebhookAckAfterEnqueue
)

// WebhookDedupState 是事务型去重器的原子预留结果。
type WebhookDedupState int

const (
	WebhookDedupAcquired WebhookDedupState = iota
	WebhookDedupCompleted
	WebhookDedupInFlight
)

// WebhookDeduplicator 可由数据库或缓存实现，以便多实例共享事件去重状态。
// duplicate=true 表示该 SN 已处理过；实现必须原子地检查并记录 SN。
type WebhookDeduplicator interface {
	CheckAndStore(ctx context.Context, sn int, ttl time.Duration) (duplicate bool, err error)
}

// WebhookTransactionalDeduplicator 在处理前原子预留事件，在成功后提交，失败时释放。
// key 同时包含SN和负载摘要，避免SN回卷误判。分布式实现必须原子预留，
// 并且只有所有权reservation匹配时才能提交或释放，防止过期worker操作新租约。
type WebhookTransactionalDeduplicator interface {
	Reserve(ctx context.Context, key string, lease time.Duration) (state WebhookDedupState, reservation string, err error)
	Complete(ctx context.Context, key, reservation string, ttl time.Duration) error
	Release(ctx context.Context, key, reservation string) error
}

type memoryWebhookDedupEntry struct {
	state       WebhookDedupState
	reservation string
	expiresAt   time.Time
}

// MemoryWebhookDeduplicator 是有界、TTL 型的进程内去重器。
type MemoryWebhookDeduplicator struct {
	mu              sync.Mutex
	entries         map[string]memoryWebhookDedupEntry
	maxEntries      int
	nextReservation uint64
	now             func() time.Time
}

func NewMemoryWebhookDeduplicator(maxEntries int) *MemoryWebhookDeduplicator {
	if maxEntries <= 0 {
		maxEntries = defaultWebhookDedupMax
	}
	return &MemoryWebhookDeduplicator{
		entries:    make(map[string]memoryWebhookDedupEntry),
		maxEntries: maxEntries,
		now:        time.Now,
	}
}

func (d *MemoryWebhookDeduplicator) CheckAndStore(_ context.Context, sn int, ttl time.Duration) (bool, error) {
	if sn <= 0 {
		return false, nil
	}
	key := fmt.Sprintf("legacy-sn:%d", sn)
	state, reservation, err := d.Reserve(context.Background(), key, ttl)
	if err != nil {
		return false, err
	}
	if state != WebhookDedupAcquired {
		return true, nil
	}
	if err := d.Complete(context.Background(), key, reservation, ttl); err != nil {
		return false, err
	}
	return false, nil
}

func (d *MemoryWebhookDeduplicator) Reserve(_ context.Context, key string, lease time.Duration) (WebhookDedupState, string, error) {
	if key == "" {
		return WebhookDedupAcquired, "", nil
	}
	if lease <= 0 {
		lease = defaultWebhookLease
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cleanupLocked(now)
	if entry, exists := d.entries[key]; exists && entry.expiresAt.After(now) {
		if entry.state == WebhookDedupCompleted {
			return WebhookDedupCompleted, "", nil
		}
		return WebhookDedupInFlight, "", nil
	}
	if !d.ensureCapacityLocked() {
		return WebhookDedupInFlight, "", ErrWebhookDedupCapacity
	}
	d.nextReservation++
	reservation := strconv.FormatUint(d.nextReservation, 10)
	d.entries[key] = memoryWebhookDedupEntry{state: WebhookDedupInFlight, reservation: reservation, expiresAt: now.Add(lease)}
	return WebhookDedupAcquired, reservation, nil
}

func (d *MemoryWebhookDeduplicator) Complete(_ context.Context, key, reservation string, ttl time.Duration) error {
	if key == "" {
		return nil
	}
	if ttl <= 0 {
		ttl = defaultWebhookDedupTTL
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cleanupLocked(now)
	entry, exists := d.entries[key]
	if !exists || entry.state != WebhookDedupInFlight || entry.reservation != reservation {
		return ErrWebhookReservationLost
	}
	d.entries[key] = memoryWebhookDedupEntry{state: WebhookDedupCompleted, reservation: reservation, expiresAt: now.Add(ttl)}
	return nil
}

func (d *MemoryWebhookDeduplicator) Release(_ context.Context, key, reservation string) error {
	d.mu.Lock()
	entry, exists := d.entries[key]
	if exists && entry.state == WebhookDedupInFlight && entry.reservation == reservation {
		delete(d.entries, key)
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()
	return ErrWebhookReservationLost
}

func (d *MemoryWebhookDeduplicator) cleanupLocked(now time.Time) {
	for key, entry := range d.entries {
		if !entry.expiresAt.After(now) {
			delete(d.entries, key)
		}
	}
}

func (d *MemoryWebhookDeduplicator) ensureCapacityLocked() bool {
	if len(d.entries) < d.maxEntries {
		return true
	}
	oldestKey := ""
	var oldestExpiry time.Time
	for key, entry := range d.entries {
		if entry.state != WebhookDedupCompleted {
			continue
		}
		if oldestExpiry.IsZero() || entry.expiresAt.Before(oldestExpiry) {
			oldestKey = key
			oldestExpiry = entry.expiresAt
		}
	}
	if oldestKey == "" {
		return false
	}
	delete(d.entries, oldestKey)
	return true
}

type WebhookOption func(*WebhookHandler)

// WithWebhookDeduplicator 注入持久化或分布式去重器。
func WithWebhookDeduplicator(deduplicator WebhookDeduplicator) WebhookOption {
	return func(handler *WebhookHandler) {
		handler.deduplicator = deduplicator
	}
}

// WithWebhookTransactionalDeduplicator 注入支持预留所有权的持久化或分布式去重器。
func WithWebhookTransactionalDeduplicator(deduplicator WebhookTransactionalDeduplicator) WebhookOption {
	return func(handler *WebhookHandler) {
		if deduplicator == nil {
			handler.configErr = fmt.Errorf("Webhook事务型去重器不能为空")
			return
		}
		handler.transactionalDeduplicator = deduplicator
	}
}

// WithWebhookDedupTTL 设置已完成事件在去重存储中的有效期。
func WithWebhookDedupTTL(ttl time.Duration) WebhookOption {
	return func(handler *WebhookHandler) {
		handler.dedupTTL = ttl
	}
}

// WithWebhookProcessingTTL 设置事务型去重预留的最长处理租约。
func WithWebhookProcessingTTL(ttl time.Duration) WebhookOption {
	return func(handler *WebhookHandler) {
		handler.processingTTL = ttl
	}
}

// WithWebhookAckMode 设置Webhook确认时机。默认在处理完成后确认。
func WithWebhookAckMode(mode WebhookAckMode) WebhookOption {
	return func(handler *WebhookHandler) {
		handler.ackMode = mode
	}
}

// WithWebhookBodyLimits 设置压缩前和解压后的最大请求体字节数。
func WithWebhookBodyLimits(maxBodyBytes, maxDecodedBytes int64) WebhookOption {
	return func(handler *WebhookHandler) {
		handler.maxBodyBytes = maxBodyBytes
		handler.maxDecodedBytes = maxDecodedBytes
	}
}

// WithWebhookDispatch 设置有界事件队列容量和worker数量。
func WithWebhookDispatch(queueSize, workers int) WebhookOption {
	return func(handler *WebhookHandler) {
		handler.queueSize = queueSize
		handler.workerCount = workers
	}
}

// WebhookHandler 处理 KOOK Webhook 验证、解密、解压、去重和事件分发。
type WebhookHandler struct {
	client                    *Client
	encryptKey                string
	verifyToken               string
	dispatcher                *eventDispatcher
	deduplicator              WebhookDeduplicator
	transactionalDeduplicator WebhookTransactionalDeduplicator
	dedupTTL                  time.Duration
	processingTTL             time.Duration
	ackMode                   WebhookAckMode
	maxBodyBytes              int64
	maxDecodedBytes           int64
	queueSize                 int
	workerCount               int
	configErr                 error
	dispatchQueue             chan webhookDispatchJob
	dispatchSlots             chan struct{}
	queueMu                   sync.RWMutex
	closed                    bool
	workerWG                  sync.WaitGroup
	workersDone               chan struct{}
	serverMu                  sync.Mutex
	server                    *http.Server
}

type webhookDispatchJob struct {
	event         *Event
	dedupKey      string
	reservation   string
	transactional WebhookTransactionalDeduplicator
	dedupTTL      time.Duration
	done          chan error
}

type WebhookMessage struct {
	S  int             `json:"s"`
	D  json.RawMessage `json:"d"`
	SN int             `json:"sn"`
}

type encryptedWebhookMessage struct {
	Encrypt string `json:"encrypt"`
}

type webhookPayloadMeta struct {
	ChannelType EventChannelType `json:"channel_type"`
	VerifyToken string           `json:"verify_token"`
	Challenge   string           `json:"challenge"`
}

func NewWebhookHandler(client *Client, encryptKey, verifyToken string, options ...WebhookOption) *WebhookHandler {
	handler, err := newWebhookHandler(client, encryptKey, verifyToken, options...)
	if err != nil {
		handler.configErr = err
	}
	return handler
}

// NewWebhookHandlerWithError 创建经过完整配置校验的Webhook处理器。
func NewWebhookHandlerWithError(client *Client, encryptKey, verifyToken string, options ...WebhookOption) (*WebhookHandler, error) {
	handler, err := newWebhookHandler(client, encryptKey, verifyToken, options...)
	if err != nil {
		return nil, err
	}
	return handler, nil
}

func newWebhookHandler(client *Client, encryptKey, verifyToken string, options ...WebhookOption) (*WebhookHandler, error) {
	handler := &WebhookHandler{
		client:          client,
		encryptKey:      encryptKey,
		verifyToken:     verifyToken,
		dispatcher:      newEventDispatcher(),
		deduplicator:    NewMemoryWebhookDeduplicator(defaultWebhookDedupMax),
		dedupTTL:        defaultWebhookDedupTTL,
		processingTTL:   defaultWebhookLease,
		ackMode:         WebhookAckAfterDispatch,
		maxBodyBytes:    defaultWebhookMaxBody,
		maxDecodedBytes: defaultWebhookMaxData,
		queueSize:       defaultWebhookQueue,
		workerCount:     defaultWebhookWorkers,
		workersDone:     make(chan struct{}),
	}
	for _, option := range options {
		if option == nil {
			return handler, fmt.Errorf("Webhook配置选项不能为空")
		}
		option(handler)
	}
	if handler.configErr != nil {
		return handler, handler.configErr
	}
	if client == nil || client.logger == nil || client.closed.Load() {
		return handler, fmt.Errorf("Webhook客户端不能为空")
	}
	if strings.TrimSpace(verifyToken) == "" {
		return handler, fmt.Errorf("webhook verifyToken不能为空")
	}
	if len(encryptKey) > 32 {
		return handler, fmt.Errorf("webhook encryptKey长度不能超过32字节")
	}
	if handler.deduplicator == nil {
		return handler, fmt.Errorf("Webhook去重器不能为空")
	}
	if handler.dedupTTL <= 0 {
		return handler, fmt.Errorf("Webhook去重TTL必须大于0")
	}
	if handler.processingTTL <= 0 {
		return handler, fmt.Errorf("Webhook处理租约必须大于0")
	}
	if handler.ackMode != WebhookAckAfterDispatch && handler.ackMode != WebhookAckAfterEnqueue {
		return handler, fmt.Errorf("Webhook确认模式无效")
	}
	if handler.ackMode == WebhookAckAfterDispatch {
		if handler.transactionalDeduplicator == nil {
			transactional, ok := handler.deduplicator.(WebhookTransactionalDeduplicator)
			if !ok {
				return handler, fmt.Errorf("Webhook处理完成确认模式要求事务型去重器")
			}
			handler.transactionalDeduplicator = transactional
		}
	}
	if handler.maxBodyBytes <= 0 || handler.maxDecodedBytes <= 0 {
		return handler, fmt.Errorf("Webhook请求体限制无效")
	}
	if handler.queueSize <= 0 || handler.workerCount != 1 {
		return handler, fmt.Errorf("Webhook派发配置无效")
	}
	handler.dispatchQueue = make(chan webhookDispatchJob, handler.queueSize)
	handler.dispatchSlots = make(chan struct{}, handler.queueSize)
	for index := 0; index < handler.workerCount; index++ {
		handler.workerWG.Add(1)
		go handler.runWorker()
	}
	go func() {
		handler.workerWG.Wait()
		close(handler.workersDone)
	}()
	return handler, nil
}

// OnMessage 注册普通消息处理器。
// 消息按类型精确匹配；接收文字消息时应同时注册 MessageTypeText 和 MessageTypeKMD。
func (wh *WebhookHandler) OnMessage(eventType MessageType, handler MessageEventHandler) {
	wh.dispatcher.onMessage(eventType, handler)
}

func (wh *WebhookHandler) OnSystemEvent(eventType SystemEventType, handler SystemEventHandler) {
	wh.dispatcher.onSystemEvent(eventType, handler)
}

func (wh *WebhookHandler) OnAnyEvent(handler RawEventHandler) {
	wh.dispatcher.onAnyEvent(handler)
}

// OnEvent 保留 v1.1.1 的数字事件注册方式。
func (wh *WebhookHandler) OnEvent(eventType int, handler EventHandler) {
	if handler == nil {
		return
	}
	wh.OnAnyEvent(func(event *Event) {
		if int(event.Type) == eventType {
			handler(event)
		}
	})
}

func (wh *WebhookHandler) HandleRequest(w http.ResponseWriter, r *http.Request) {
	if wh == nil || wh.configErr != nil {
		http.Error(w, "Webhook Unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, wh.maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		wh.client.logger.Error("读取Webhook请求体失败")
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	defer func() { _ = r.Body.Close() }()

	body, err = decodeRequestBody(body, r.Header.Get("Content-Encoding"), wh.maxDecodedBytes)
	if err != nil {
		wh.client.logger.Error("解码Webhook请求体失败")
		if errors.Is(err, ErrWebhookBodyTooLarge) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	body, err = wh.tryDecryptBody(body)
	if err != nil {
		wh.client.logger.Error("解密Webhook请求体失败")
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > wh.maxDecodedBytes {
		http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
		return
	}

	var msg WebhookMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		wh.client.logger.Error("解析Webhook消息失败")
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	challenge, err := wh.handleMessage(r.Context(), &msg)
	if err != nil {
		wh.client.logger.Error("处理Webhook消息失败")
		if errors.Is(err, ErrWebhookVerifyToken) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if errors.Is(err, ErrWebhookQueueFull) || errors.Is(err, ErrWebhookEventInFlight) || errors.Is(err, ErrWebhookDedupCapacity) || errors.Is(err, ErrWebhookClosed) {
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if challenge != "" {
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": challenge})
		return
	}
	_, _ = w.Write([]byte(`{"code":0}`))
}

func decodeRequestBody(body []byte, encoding string, limit int64) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		if json.Valid(body) {
			return body, nil
		}
		if decoded, err := readZlib(body, limit); err == nil {
			return decoded, nil
		} else if errors.Is(err, ErrWebhookBodyTooLarge) {
			return nil, err
		}
		if len(body) >= 2 && body[0] == 0x1f && body[1] == 0x8b {
			return readGzip(body, limit)
		}
		return body, nil
	case "gzip":
		return readGzip(body, limit)
	case "deflate":
		return readZlib(body, limit)
	default:
		return nil, fmt.Errorf("不支持的Content-Encoding: %s", encoding)
	}
}

func readGzip(body []byte, limit int64) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	return readLimited(reader, limit)
}

func readZlib(body []byte, limit int64) ([]byte, error) {
	reader, err := zlib.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	return readLimited(reader, limit)
}

func readLimited(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrWebhookBodyTooLarge
	}
	return data, nil
}

func (wh *WebhookHandler) tryDecryptBody(body []byte) ([]byte, error) {
	var encrypted encryptedWebhookMessage
	if err := json.Unmarshal(body, &encrypted); err != nil || encrypted.Encrypt == "" {
		return body, nil
	}
	return decryptWebhookPayload(encrypted.Encrypt, wh.encryptKey)
}

func decryptWebhookPayload(encrypted, encryptKey string) ([]byte, error) {
	if encryptKey == "" {
		return nil, fmt.Errorf("Webhook消息已加密但未配置encryptKey")
	}
	keyBytes := []byte(encryptKey)
	if len(keyBytes) < 32 {
		padded := make([]byte, 32)
		copy(padded, keyBytes)
		keyBytes = padded
	} else if len(keyBytes) > 32 {
		keyBytes = keyBytes[:32]
	}

	payload, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		return nil, fmt.Errorf("解码encrypt失败: %w", err)
	}
	if len(payload) <= aes.BlockSize {
		return nil, fmt.Errorf("encrypt内容长度异常")
	}
	iv := payload[:aes.BlockSize]
	cipherText, err := base64.StdEncoding.DecodeString(string(payload[aes.BlockSize:]))
	if err != nil {
		return nil, fmt.Errorf("解码cipher失败: %w", err)
	}
	if len(cipherText)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("cipher长度不是BlockSize整数倍")
	}
	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return nil, err
	}
	plainText := make([]byte, len(cipherText))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plainText, cipherText)
	plainText, err = pkcs7Unpad(plainText, aes.BlockSize)
	if err != nil {
		return nil, err
	}
	return plainText, nil
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, fmt.Errorf("无效的PKCS7数据")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, fmt.Errorf("无效的PKCS7填充")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, fmt.Errorf("无效的PKCS7填充字节")
		}
	}
	return data[:len(data)-pad], nil
}

func (wh *WebhookHandler) handleMessage(ctx context.Context, msg *WebhookMessage) (string, error) {
	if msg.S != SignalEvent {
		return "", nil
	}
	var meta webhookPayloadMeta
	if err := json.Unmarshal(msg.D, &meta); err != nil {
		return "", fmt.Errorf("解析Webhook元数据失败: %w", err)
	}
	if meta.VerifyToken != wh.verifyToken {
		return "", ErrWebhookVerifyToken
	}
	if meta.ChannelType == EventChannelTypeWebhookChallenge && meta.Challenge != "" {
		return meta.Challenge, nil
	}
	return "", wh.handleEvent(ctx, msg)
}

func (wh *WebhookHandler) handleEvent(ctx context.Context, msg *WebhookMessage) error {
	var event Event
	if err := json.Unmarshal(msg.D, &event); err != nil {
		return fmt.Errorf("解析事件失败: %w", err)
	}
	event.S = msg.S
	event.SN = msg.SN
	if wh.ackMode == WebhookAckAfterEnqueue {
		return wh.enqueueBeforeAck(ctx, msg, &event)
	}
	return wh.dispatchBeforeAck(ctx, msg, &event)
}

func (wh *WebhookHandler) enqueueBeforeAck(ctx context.Context, msg *WebhookMessage, event *Event) error {
	wh.queueMu.RLock()
	if wh.closed {
		wh.queueMu.RUnlock()
		return ErrWebhookClosed
	}
	select {
	case wh.dispatchSlots <- struct{}{}:
	default:
		wh.queueMu.RUnlock()
		return ErrWebhookQueueFull
	}

	duplicate, err := wh.deduplicator.CheckAndStore(ctx, msg.SN, wh.dedupTTL)
	if err != nil {
		<-wh.dispatchSlots
		wh.queueMu.RUnlock()
		return fmt.Errorf("检查Webhook事件SN失败: %w", err)
	}
	if duplicate {
		<-wh.dispatchSlots
		wh.queueMu.RUnlock()
		wh.client.logger.Debugf("忽略重复Webhook事件SN: %d", msg.SN)
		return nil
	}
	wh.dispatchQueue <- webhookDispatchJob{event: event}
	wh.queueMu.RUnlock()
	return nil
}

func (wh *WebhookHandler) dispatchBeforeAck(ctx context.Context, msg *WebhookMessage, event *Event) error {
	wh.queueMu.RLock()
	closed := wh.closed
	wh.queueMu.RUnlock()
	if closed {
		return ErrWebhookClosed
	}
	key := webhookEventDedupKey(msg)
	state, reservation, err := wh.transactionalDeduplicator.Reserve(ctx, key, wh.processingTTL)
	if err != nil {
		return fmt.Errorf("预留Webhook事件失败: %w", err)
	}
	switch state {
	case WebhookDedupCompleted:
		wh.client.logger.Debugf("忽略重复Webhook事件SN: %d", msg.SN)
		return nil
	case WebhookDedupInFlight:
		return ErrWebhookEventInFlight
	case WebhookDedupAcquired:
	default:
		wh.releaseReservation(key, reservation)
		return fmt.Errorf("webhook去重器返回了未知状态: %d", state)
	}

	wh.queueMu.RLock()
	if wh.closed {
		wh.queueMu.RUnlock()
		wh.releaseReservation(key, reservation)
		return ErrWebhookClosed
	}
	select {
	case wh.dispatchSlots <- struct{}{}:
	default:
		wh.queueMu.RUnlock()
		wh.releaseReservation(key, reservation)
		return ErrWebhookQueueFull
	}
	done := make(chan error, 1)
	wh.dispatchQueue <- webhookDispatchJob{
		event:         event,
		dedupKey:      key,
		reservation:   reservation,
		transactional: wh.transactionalDeduplicator,
		dedupTTL:      wh.dedupTTL,
		done:          done,
	}
	wh.queueMu.RUnlock()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func webhookEventDedupKey(msg *WebhookMessage) string {
	digest := sha256.Sum256(msg.D)
	return fmt.Sprintf("event:%d:%d:%x", msg.S, msg.SN, digest)
}

func (wh *WebhookHandler) releaseReservation(key, reservation string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wh.transactionalDeduplicator.Release(ctx, key, reservation); err != nil {
		wh.client.logger.Error("释放Webhook事件预留失败")
	}
}

func (wh *WebhookHandler) runWorker() {
	defer wh.workerWG.Done()
	for job := range wh.dispatchQueue {
		err := wh.dispatcher.dispatch(job.event, func(recovered any) {
			wh.client.logger.Error("事件处理器发生panic")
		})
		if job.transactional != nil {
			storeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err == nil {
				if completeErr := job.transactional.Complete(storeCtx, job.dedupKey, job.reservation, job.dedupTTL); completeErr != nil {
					err = fmt.Errorf("提交Webhook去重状态失败: %w", completeErr)
				}
			}
			cancel()
			if err != nil {
				releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 5*time.Second)
				if releaseErr := job.transactional.Release(releaseCtx, job.dedupKey, job.reservation); releaseErr != nil && !errors.Is(releaseErr, ErrWebhookReservationLost) {
					err = errors.Join(err, fmt.Errorf("释放Webhook事件预留失败: %w", releaseErr))
				}
				releaseCancel()
			}
		}
		if err != nil {
			wh.client.logger.Error("分发Webhook事件失败")
		}
		if job.done != nil {
			job.done <- err
		}
		<-wh.dispatchSlots
	}
}

func (wh *WebhookHandler) StartWebhookServer(addr, path string) error {
	if wh == nil {
		return fmt.Errorf("Webhook处理器不能为空")
	}
	if wh.configErr != nil {
		return fmt.Errorf("webhook配置无效: %w", wh.configErr)
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("Webhook路径必须以/开头")
	}
	wh.queueMu.RLock()
	closed := wh.closed
	wh.queueMu.RUnlock()
	if closed {
		return ErrWebhookClosed
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, wh.HandleRequest)
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	wh.serverMu.Lock()
	if wh.server != nil {
		wh.serverMu.Unlock()
		return fmt.Errorf("Webhook服务器已经启动")
	}
	wh.server = server
	wh.serverMu.Unlock()
	defer func() {
		wh.serverMu.Lock()
		if wh.server == server {
			wh.server = nil
		}
		wh.serverMu.Unlock()
	}()
	wh.client.logger.Infof("启动Webhook服务器: %s%s", addr, path)
	err := server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 停止接收新事件、关闭内建服务器并等待已接收事件完成。
func (wh *WebhookHandler) Shutdown(ctx context.Context) error {
	if wh == nil {
		return nil
	}
	if ctx == nil {
		return fmt.Errorf("shutdown context不能为空")
	}
	wh.serverMu.Lock()
	server := wh.server
	wh.serverMu.Unlock()
	if server != nil {
		if err := server.Shutdown(ctx); err != nil {
			return err
		}
	}

	wh.queueMu.Lock()
	if !wh.closed {
		wh.closed = true
		if wh.dispatchQueue != nil {
			close(wh.dispatchQueue)
		}
	}
	wh.queueMu.Unlock()
	if wh.workersDone == nil || wh.dispatchQueue == nil {
		return wh.configErr
	}
	select {
	case <-wh.workersDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
