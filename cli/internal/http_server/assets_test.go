package http_server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/charmbracelet/log"
	"github.com/chattocorp/chatto/cli/internal/config"
	"github.com/chattocorp/chatto/cli/internal/connectapi"
	"github.com/chattocorp/chatto/cli/internal/core"
	"github.com/chattocorp/chatto/cli/internal/core/linkpreview"
	"github.com/chattocorp/chatto/cli/internal/core/remoteimage"
	"github.com/chattocorp/chatto/cli/internal/email"
	"github.com/chattocorp/chatto/cli/internal/evtstream"
	apiv1 "github.com/chattocorp/chatto/cli/internal/pb/chatto/api/v1"
	"github.com/chattocorp/chatto/cli/internal/pb/chatto/api/v1/apiv1connect"
	evtv1 "github.com/chattocorp/chatto/cli/internal/pb/chatto/core/evt/v1"
	"github.com/chattocorp/chatto/cli/internal/testutil"
	"github.com/chattocorp/chatto/cli/internal/testutil/fakes3"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/types/known/timestamppb"
	// 【本地改动 2026-12-13 合并上游】fork 的 legacyTransformURL 仍需签旧式
	// ?access= ticket，随上游模块路径迁移到 github.com/chattocorp/chatto/cli。
	"github.com/chattocorp/chatto/cli/pkg/signedurl"
)

// ============================================================================
// Asset Test Helpers
// ============================================================================

// assetTestEnv holds all test dependencies for asset tests
type assetTestEnv struct {
	server   *httptest.Server
	client   *http.Client
	core     *core.ChattoCore
	ctx      context.Context
	js       jetstream.JetStream
	previews *linkpreview.Cache
}

// legacyTransformURL builds the pre-2026-09-12 derivative URL for a stored
// attachment: /assets/files/{assetID}/image/960x400/contain, carrying an access
// ticket signed for those transform parameters.
//
// 【本地改动 2026-09-12】fork 的 URL 生成层已不再产出这种链接，但已经发出去的旧链接
// （旧客户端缓存、CDN、被粘贴到别处的 URL）仍然会打到这里，必须仍然可用。
//
// 【本地改动 2026-09-13】ticket 的签名绑定变换参数（signedurl.MatchesTransform），
// 原图 URL 上的 ticket 签名里没有 width/height/fit，直接复用会被
// resolveStableAssetViewerID 判为「ticket does not match derivative」而 403。
// 故此处重新签一张匹配 960x400/contain 的 ticket，模拟旧客户端当时拿到的形态。
func legacyTransformURL(t *testing.T, attachmentID, userID, originalURL string) string {
	t.Helper()
	ticket, err := signedurl.SignedAssetAccessTicket("test-signing-secret-32-bytes-!!", signedurl.AssetAccessTicket{
		AssetID:   attachmentID,
		UserID:    userID,
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
		Width:     960,
		Height:    400,
		Fit:       "contain",
	})
	if err != nil {
		t.Fatalf("Failed to sign legacy transform ticket: %v", err)
	}
	// 原图 URL 形如 /assets/files/{assetID}，旧变换 URL 形如
	// /assets/files/{assetID}/image/960x400/contain——变换段追加在 assetID 之后。
	// 若 URL 带 {fn.ext} 尾段（fork 的公开 URL 形态），尾段要留在变换段之后。
	base, _, _ := strings.Cut(originalURL, "?")
	// 原图 URL 可能是绝对 URL（assetURLView 会补上 origin），只取 path 部分。
	if u, err := url.Parse(base); err == nil && u.Path != "" {
		base = u.Path
	}
	const prefix = "/assets/files/"
	id := strings.TrimPrefix(base, prefix)
	rest := ""
	if i := strings.Index(id, "/"); i >= 0 {
		rest = id[i:] // {fn.ext} 尾段
		id = id[:i]
	}
	return prefix + id + "/image/960x400/contain" + rest + "?access=" + ticket
}

// setupAssetTestServer creates a test server for asset testing with caching enabled.
func setupAssetTestServer(t *testing.T) *assetTestEnv {
	return setupAssetTestServerWithConfig(t, false)
}

// setupAssetTestServerWithS3 mirrors setupAssetTestServer but routes
// attachments through an in-memory fake S3 server. Use this to test the
// S3 presigned-redirect code path in the asset handlers (the path that
// previously contained an authorization bypass on empty room ID).
func setupAssetTestServerWithS3(t *testing.T) *assetTestEnv {
	return setupAssetTestServerWithConfig(t, true)
}

func setupAssetTestServerWithS3AndVideo(t *testing.T) *assetTestEnv {
	return setupAssetTestServerWithOptions(t, true, true)
}

func setupAssetTestServerWithConfig(t *testing.T, useS3 bool) *assetTestEnv {
	return setupAssetTestServerWithOptions(t, useS3, false)
}

func setupAssetTestServerWithBypassTransform(t *testing.T, bypass bool) *assetTestEnv {
	return setupAssetTestServerWithConfigOptions(t, false, false, &bypass)
}

func setupAssetTestServerWithOptions(t *testing.T, useS3 bool, videoEnabled bool) *assetTestEnv {
	return setupAssetTestServerWithConfigOptions(t, useS3, videoEnabled, nil)
}

func setupAssetTestServerWithConfigOptions(t *testing.T, useS3 bool, videoEnabled bool, bypassTransform *bool) *assetTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	_, nc := testutil.StartSharedNATS(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	assetsCfg := config.AssetsConfig{
		SigningSecret:   "test-signing-secret-32-bytes-!!",
		MaxUploadSize:   10 * 1024 * 1024, // 10MB
		BypassTransform: bypassTransform,
	}
	if useS3 {
		s3Server := fakes3.NewServer(t)

		useSSL := false
		pathStyle := true
		assetsCfg.StorageBackend = config.StorageBackendS3
		assetsCfg.S3 = config.S3Config{
			Endpoint:        s3Server.EndpointHost(),
			Bucket:          "test-bucket",
			AccessKeyID:     "test-key",
			SecretAccessKey: "test-secret",
			UseSSL:          &useSSL,
			PathStyle:       &pathStyle,
		}
	}
	coreConfig := config.CoreConfig{
		Assets: assetsCfg,
	}
	chattoCore, err := core.NewChattoCore(ctx, nc, coreConfig)
	if err != nil {
		t.Fatalf("Failed to create ChattoCore: %v", err)
	}
	startCoreServices(t, chattoCore)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("Create JetStream test client: %v", err)
	}
	runtimeState, err := js.KeyValue(ctx, "RUNTIME_STATE")
	if err != nil {
		t.Fatalf("Open RUNTIME_STATE test cache: %v", err)
	}

	// Create router with session middleware
	router := gin.New()
	router.Use(gin.Recovery())

	sessionStore := cookie.NewStore([]byte("test-secret-key-32-bytes-long!!"))
	sessionStore.Options(sessions.Options{
		MaxAge:   60 * 60 * 24 * 90,
		HttpOnly: true,
		Secure:   false,
		Path:     "/",
	})
	router.Use(sessions.Sessions("chatto_session", sessionStore))

	// Create HTTPServer
	s := &HTTPServer{
		config: config.ChattoConfig{
			Auth: config.AuthConfig{},
			Webserver: config.WebserverConfig{
				URL:                 "http://localhost:4000",
				CookieSigningSecret: "test-secret-key-32-bytes-long!!",
			},
			Core: coreConfig,
			Video: config.VideoConfig{
				Enabled: videoEnabled,
			},
		},
		nc:     nc,
		router: router,
		core:   chattoCore,
		mailer: email.NewMockSender(true),
		logger: log.WithPrefix("test"),
	}

	s.setupAuthRoutes()
	s.setupConnectAPI()
	s.setupAssetRoutes()

	ts := httptest.NewServer(router)
	t.Cleanup(func() { ts.Close() })

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &assetTestEnv{
		server:   ts,
		client:   client,
		core:     chattoCore,
		ctx:      ctx,
		js:       js,
		previews: linkpreview.NewCache(runtimeState),
	}
}

// url returns the test server URL for an asset path or an API-issued asset
// URL. API responses carry absolute URLs on the configured public origin, which
// differs from the httptest listener address.
func (env *assetTestEnv) url(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || !parsed.IsAbs() {
		return env.server.URL + raw
	}
	return env.server.URL + parsed.RequestURI()
}

// login authenticates a user
func (env *assetTestEnv) login(t *testing.T, login, password string) {
	t.Helper()

	loginBody := fmt.Sprintf(`{"login":"%s","password":"%s"}`, login, password)
	req, err := http.NewRequest(http.MethodPost, env.url("/auth/browser/login"), bytes.NewReader([]byte(loginBody)))
	if err != nil {
		t.Fatalf("Create login request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(connectapi.BrowserAuthenticationModeHeader, connectapi.BrowserAuthenticationModeCookie)
	req.Header.Set("Origin", env.server.URL)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("Failed to login: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Login failed with status %d", resp.StatusCode)
	}
}

// createAssetTestPNG creates a simple PNG image for testing
func createAssetTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	// Fill with a test color
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{R: 100, G: 150, B: 200, A: 255})
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("Failed to encode PNG: %v", err)
	}
	return buf.Bytes()
}

func markPublicServerAssetForTest(t *testing.T, env *assetTestEnv, assetID string) {
	t.Helper()
	store := env.core.ServerStore()
	info, err := store.GetInfo(env.ctx, assetID)
	if err != nil {
		t.Fatalf("GetInfo public marker fixture: %v", err)
	}
	headers := maps.Clone(info.Headers)
	if headers == nil {
		headers = make(map[string][]string)
	}
	headers.Set(core.ServerAssetVisibilityHeader, core.ServerAssetVisibilityPublic)
	headers.Set(core.ServerAssetVisibilityNUIDHeader, info.NUID)
	headers.Set(core.ServerAssetVisibilityDigestHeader, info.Digest)
	if err := store.UpdateMeta(env.ctx, assetID, jetstream.ObjectMeta{
		Name:        assetID,
		Description: info.Description,
		Headers:     headers,
		Metadata:    maps.Clone(info.Metadata),
	}); err != nil {
		t.Fatalf("UpdateMeta public marker fixture: %v", err)
	}
}

func appendRoomTimelineAssetTestEvent(t *testing.T, env *assetTestEnv, roomID string, event *evtv1.Event) {
	t.Helper()
	event.Id = core.NewEventID()
	event.ActorId = core.SystemActorID
	event.CreatedAt = timestamppb.Now()
	if _, err := env.core.EventPublisher.AppendEventually(
		env.ctx, evtstream.RoomAggregate(roomID).SubjectFor(event), event,
	); err != nil {
		t.Fatalf("append room timeline fixture: %v", err)
	}
	if err := env.core.WaitForProjectionsCurrent(env.ctx); err != nil {
		t.Fatalf("wait for room timeline fixture projections: %v", err)
	}
}

func appendAssetProjectionTestEvent(t *testing.T, env *assetTestEnv, assetID string, event *evtv1.Event) {
	t.Helper()
	event.Id = core.NewEventID()
	event.ActorId = core.SystemActorID
	event.CreatedAt = timestamppb.Now()
	if _, err := env.core.EventPublisher.AppendEventually(
		env.ctx, evtstream.AssetAggregate(assetID).SubjectFor(event), event,
	); err != nil {
		t.Fatalf("append asset fixture: %v", err)
	}
	if err := env.core.WaitForProjectionsCurrent(env.ctx); err != nil {
		t.Fatalf("wait for asset fixture projections: %v", err)
	}
}

func (env *assetTestEnv) postAssetMessageWithAttachment(t *testing.T, roomID, body string, fileData []byte, fileName string) (string, *apiv1.MessageAttachment) {
	t.Helper()
	return env.postAssetMessageWithAttachmentContentType(t, roomID, body, fileData, fileName, "image/png")
}

func (env *assetTestEnv) postAssetMessageWithAttachmentContentType(t *testing.T, roomID, body string, fileData []byte, fileName, contentType string) (string, *apiv1.MessageAttachment) {
	t.Helper()

	assetUploadClient := apiv1connect.NewAssetUploadServiceClient(env.client, env.server.URL+connectAPIPrefix)
	sum := sha256.Sum256(fileData)
	created, err := assetUploadClient.CreateUpload(env.ctx, connect.NewRequest(&apiv1.CreateUploadRequest{
		RoomId:      roomID,
		Filename:    fileName,
		ContentType: contentType,
		Size:        int64(len(fileData)),
		Sha256:      hex.EncodeToString(sum[:]),
	}))
	if err != nil {
		t.Fatalf("Failed to create asset upload: %v", err)
	}
	chunkSum := sha256.Sum256(fileData)
	if _, err := assetUploadClient.UploadChunk(env.ctx, connect.NewRequest(&apiv1.UploadChunkRequest{
		UploadId:    created.Msg.GetUpload().GetUploadId(),
		Content:     fileData,
		ChunkSha256: hex.EncodeToString(chunkSum[:]),
	})); err != nil {
		t.Fatalf("Failed to upload asset chunk: %v", err)
	}
	completed, err := assetUploadClient.CompleteUpload(env.ctx, connect.NewRequest(&apiv1.CompleteUploadRequest{
		UploadId: created.Msg.GetUpload().GetUploadId(),
	}))
	if err != nil {
		t.Fatalf("Failed to complete asset upload: %v", err)
	}
	assetID := completed.Msg.GetAsset().GetId()
	if assetID == "" {
		t.Fatal("Completed asset upload returned empty asset id")
	}

	client := apiv1connect.NewMessageServiceClient(env.client, env.server.URL+connectAPIPrefix)
	req := connect.NewRequest(&apiv1.CreateMessageRequest{
		RoomId:             roomID,
		Body:               body,
		AttachmentAssetIds: []string{assetID},
	})
	resp, err := client.CreateMessage(env.ctx, req)
	if err != nil {
		t.Fatalf("Failed to post message with attachment: %v", err)
	}
	message := resp.Msg.GetMessage()
	if message == nil {
		t.Fatal("Expected posted message")
	}
	if len(message.GetAttachments()) == 0 {
		t.Fatal("Expected at least one attachment")
	}
	return message.GetId(), message.GetAttachments()[0]
}

func (env *assetTestEnv) deleteAssetMessage(t *testing.T, roomID, eventID string) {
	t.Helper()

	client := apiv1connect.NewMessageServiceClient(env.client, env.server.URL+connectAPIPrefix)
	req := connect.NewRequest(&apiv1.DeleteMessageRequest{
		RoomId:  roomID,
		EventId: eventID,
	})
	if _, err := client.DeleteMessage(env.ctx, req); err != nil {
		t.Fatalf("Failed to delete message: %v", err)
	}
}

// ============================================================================
// Asset Caching Tests
// ============================================================================

// 【本地改动 2026-12-13 合并上游】保留上游新增的 HEIC 覆盖，但把「预览」断言改成
// fork 语义：fork 无请求期衍生图，GetThumbnailAssetUrl 与 GetAssetUrl 是同一个原图
// URL（无 /image/ 变换段），因此不存在上游断言的 image/jpeg 预览；HEIC 在 fork 侧
// 原样存储、原样返回（服务端 ffmpeg 无 heif 解码器，无法重编码成 AVIF）。
func TestAsset_HEICPreviewAndOriginal(t *testing.T) {
	env := setupAssetTestServer(t)
	user, err := env.core.CreateUser(env.ctx, core.SystemActorID, "heicuser", "HEIC User", "password123")
	if err != nil {
		t.Fatal(err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "heicroom", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatal(err)
	}
	env.login(t, "heicuser", "password123")
	data, err := os.ReadFile("../assets/testdata/photo.heic")
	if err != nil {
		t.Fatal(err)
	}
	_, attachment := env.postAssetMessageWithAttachmentContentType(t, room.Id, "HEIC image", data, "photo.heic", "image/heic")

	originalURL := attachment.GetAssetUrl().GetUrl()
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()
	if originalURL == "" || thumbnailURL == "" {
		t.Fatal("missing asset URL")
	}
	// fork 不签发附件变换 URL：缩略图 URL 必须就是原图 URL，且不带 /image/ 段。
	if thumbnailURL != originalURL {
		t.Fatalf("thumbnail URL = %q, want the original asset URL %q", thumbnailURL, originalURL)
	}
	if strings.Contains(thumbnailURL, "/image/") {
		t.Fatalf("thumbnail URL = %q, fork issues no attachment transform URL", thumbnailURL)
	}

	for _, assetURL := range []string{originalURL, thumbnailURL} {
		response, err := env.client.Get(env.url(assetURL))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("asset response: %d, %v", response.StatusCode, err)
		}
		if !bytes.Equal(body, data) || response.Header.Get("Content-Type") != "image/heic" {
			t.Fatal("original HEIC changed")
		}
	}
}

// TestAsset_TransformedImage_CacheHitMiss verifies the cache behaviour of
// attachment delivery under the fork's no-derivative policy.
//
// 【本地改动 2026-09-12/13】跟随 0b1610267（no derivatives）与 5ee7a0fb9
// （override attachment transform URLs to the original URL）：附件不再产生请求期
// 衍生图，GetThumbnailAssetUrl 与 GetAssetUrl 是同一个原图 URL。原图直出不经 resize
// 缓存，所以第二次请求拿不到 X-Cache: HIT——上游此测试断言 HIT，断言方向与 fork 语义相反。
//
// 本测试改为守护 fork 的实际回归面：
//
//	① 缩略图 URL 不带 /image/ 变换段，且与原图 URL 相同；
//	② 旧版本已经发出去的 /image/ 衍生图 URL 仍然可用，返回存储的原图字节并标 X-Cache: BYPASS。
func TestAsset_TransformedImage_CacheHitMiss(t *testing.T) {
	env := setupAssetTestServer(t)

	// Create user and room
	user, err := env.core.CreateUser(env.ctx, "system", "cacheuser", "Cache User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "testroom", "Test Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}

	// Join room
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	// Login
	env.login(t, "cacheuser", "password123")

	// Upload an attachment via postMessage mutation
	imageData := createAssetTestPNG(t, 800, 600)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "Test message with image", imageData, "test-image.png")
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()
	if thumbnailURL == "" {
		t.Fatal("Expected thumbnail asset URL")
	}

	// 【本地改动 2026-09-13】fork 取消衍生图：缩略图 URL 就是原图 URL，且不带变换段。
	assetURL := attachment.GetAssetUrl().GetUrl()
	if thumbnailURL != assetURL {
		t.Fatalf("thumbnail URL = %q, want the original asset URL %q", thumbnailURL, assetURL)
	}
	if strings.Contains(thumbnailURL, "/image/") {
		t.Fatalf("thumbnail URL = %q, fork issues no attachment transform URL", thumbnailURL)
	}

	// 原图直出必须 200，且回的就是存储的原始字节。
	originalResp, err := env.client.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to get original image: %v", err)
	}
	original, err := io.ReadAll(originalResp.Body)
	originalResp.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read original image: %v", err)
	}
	if !bytes.Equal(original, imageData) {
		t.Fatal("original URL must serve the stored original bytes")
	}

	// 旧版本发出去的 /image/ 衍生图 URL 仍须可用：返回原图字节并标 X-Cache: BYPASS。
	legacyURL := legacyTransformURL(t, attachment.GetId(), user.Id, assetURL)
	legacyResp, err := env.client.Get(env.url(legacyURL))
	if err != nil {
		t.Fatalf("Failed to get legacy transform URL: %v", err)
	}
	legacy, err := io.ReadAll(legacyResp.Body)
	legacyResp.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read legacy transform URL: %v", err)
	}
	if legacyResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy transform URL status = %d, want %d", legacyResp.StatusCode, http.StatusOK)
	}
	if got := legacyResp.Header.Get("X-Cache"); got != "BYPASS" {
		t.Fatalf("legacy transform URL: X-Cache = %q, want BYPASS", got)
	}
	if !bytes.Equal(legacy, imageData) {
		t.Fatal("legacy transform URL must serve the stored original bytes")
	}
}

// TestAsset_TransformedAttachmentUsesCompressedProfileAndVersionedCache guards
// attachment delivery under the fork's no-derivative policy.
//
// 【本地改动 2026-09-12/13】跟随 0b1610267（no derivatives）与 5ee7a0fb9（override
// attachment transform URLs to the original URL）。上游此测试断言三件在 fork 里
// 不成立的事：缩略图 URL 带 /960x400/contain 变换段、响应字节等于
// AttachmentDerivativeJPEGQuality 压缩后的变换结果、resize 缓存 key 带
// attachment-stable-v2 版本前缀。fork 不在请求期做变换，所以三者都不该发生。
//
// 改为守护 fork 的实际回归面：
//
//	① 缩略图 URL 与原图 URL 相同且不带 /image/ 段；
//	② 原图 URL 返回存储的原始字节（未压缩、未缩放）；
//	③ 旧 /image/ 衍生图 URL 仍可用，返回原图字节并标 X-Cache: BYPASS；
//	④ 旧缓存 key 里预埋的条目不会被原图路径命中（无派生则无 resize 缓存写入）。
func TestAsset_TransformedAttachmentUsesCompressedProfileAndVersionedCache(t *testing.T) {
	env := setupAssetTestServer(t)

	user, err := env.core.CreateUser(env.ctx, "system", "compressedimageuser", "Compressed Image User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "compressed-images", "Compressed Images")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}
	env.login(t, "compressedimageuser", "password123")

	imageData := createAssetTestPNG(t, 1200, 800)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "compressed image", imageData, "compressed.png")
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()

	// ① fork 取消衍生图：缩略图 URL 就是原图 URL，不带变换段。
	assetURL := attachment.GetAssetUrl().GetUrl()
	if thumbnailURL != assetURL {
		t.Fatalf("thumbnail URL = %q, want the original asset URL %q", thumbnailURL, assetURL)
	}
	if strings.Contains(thumbnailURL, "/image/") {
		t.Fatalf("thumbnail URL = %q, fork issues no attachment transform URL", thumbnailURL)
	}

	// 预埋一条旧命名空间的 resize 缓存，验证原图路径不会命中它。
	oldCacheKey := core.ImageCacheKey("attachment-stable", attachment.GetId(), 960, 400, "contain")
	if err := env.core.StoreCachedResize(env.ctx, oldCacheKey, []byte("old-quality-cache-entry")); err != nil {
		t.Fatalf("Failed to seed old attachment cache namespace: %v", err)
	}

	// ② 原图 URL 返回存储的原始字节——未缩放、未按派生 profile 压缩。
	resp, err := env.client.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to get original attachment: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read original attachment: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("original attachment status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if !bytes.Equal(got, imageData) {
		t.Fatal("original URL must serve the stored original bytes, not a derivative")
	}

	// ③ 旧 /image/ 衍生图 URL 仍须可用：返回原图字节并标 X-Cache: BYPASS。
	legacyURL := legacyTransformURL(t, attachment.GetId(), user.Id, assetURL)
	legacyResp, err := env.client.Get(env.url(legacyURL))
	if err != nil {
		t.Fatalf("Failed to get legacy transform URL: %v", err)
	}
	legacy, err := io.ReadAll(legacyResp.Body)
	legacyResp.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read legacy transform URL: %v", err)
	}
	if legacyResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy transform URL status = %d, want %d", legacyResp.StatusCode, http.StatusOK)
	}
	if got := legacyResp.Header.Get("X-Cache"); got != "BYPASS" {
		t.Fatalf("legacy transform URL: X-Cache = %q, want BYPASS", got)
	}
	if !bytes.Equal(legacy, imageData) {
		t.Fatal("legacy transform URL must serve the stored original bytes")
	}

	// ④ 附件不再产生衍生图，resize 缓存必须保持为空（预埋条目不被消费也不被写出）。
	cacheKey := core.ImageCacheKey(AttachmentStableCachePrefix, attachment.GetId(), 960, 400, "contain")
	if cached, err := env.core.GetCachedResize(env.ctx, cacheKey); err != nil {
		t.Fatalf("Failed to read attachment resize cache: %v", err)
	} else if len(cached) != 0 {
		t.Fatalf("attachment resize cache = %d bytes, want empty: fork issues no derivatives", len(cached))
	}
}

// TestAsset_TransformBypassConfig verifies that BypassTransform bypasses
// authentication and transformation, returns the stored original bytes, and
// force-caches the response.
func TestAsset_TransformBypassConfig(t *testing.T) {
	env := setupAssetTestServer(t)

	user, err := env.core.CreateUser(env.ctx, core.SystemActorID, "bypassuser", "Bypass User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "bypass-assets", "Bypass Assets")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}
	env.login(t, "bypassuser", "password123")

	imageData := createAssetTestPNG(t, 120, 90)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "bypass image", imageData, "bypass.png")

	unauthClient := &http.Client{}
	legacyURL := fmt.Sprintf("/assets/files/%s/image/200x200/contain", attachment.GetId())
	for _, target := range []string{
		legacyURL,
		legacyURL + "?access=not-a-valid-ticket",
		fmt.Sprintf("/assets/files/%s/image/960x400/contain/bypass.png", attachment.GetId()),
	} {
		resp, err := unauthClient.Get(env.url(target))
		if err != nil {
			t.Fatalf("Failed to get bypassed attachment transform %q: %v", target, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("Failed to read bypassed attachment transform %q: %v", target, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("bypassed attachment transform %q status = %d, want 200", target, resp.StatusCode)
		}
		if got := resp.Header.Get("X-Cache"); got != "BYPASS" {
			t.Fatalf("X-Cache for %q = %q, want BYPASS", target, got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("Cache-Control for %q = %q, want force cache", target, got)
		}
		if got := resp.Header.Get("Vary"); got != "Accept-Encoding" {
			t.Fatalf("Vary for %q = %q, want Accept-Encoding", target, got)
		}
		if !bytes.Equal(body, imageData) {
			t.Fatalf("bypassed attachment transform %q did not return stored original bytes", target)
		}
	}

	// Server asset legacy transform URLs follow the same bypass + force-cache path.
	branding, err := env.core.UploadServerBanner(env.ctx, bytes.NewReader(imageData))
	if err != nil {
		t.Fatalf("Failed to upload server banner: %v", err)
	}
	if err := env.core.SetServerBanner(env.ctx, "system", branding); err != nil {
		t.Fatalf("Failed to set server banner: %v", err)
	}
	assetPath := core.ServerAssetDeliveryKey(branding)
	signedPath := signedurl.SignedTransformPath("test-signing-secret-32-bytes-!!", core.ServerAssetSignResource, assetPath, 200, 200, "contain")
	serverResp, err := unauthClient.Get(env.url("/assets/server/" + assetPath + "/t/" + signedPath))
	if err != nil {
		t.Fatalf("Failed to get bypassed server asset transform: %v", err)
	}
	serverBody, err := io.ReadAll(serverResp.Body)
	serverResp.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read bypassed server asset transform: %v", err)
	}
	if serverResp.StatusCode != http.StatusOK {
		t.Fatalf("bypassed server asset transform status = %d, want 200", serverResp.StatusCode)
	}
	if got := serverResp.Header.Get("X-Cache"); got != "BYPASS" {
		t.Fatalf("server asset X-Cache = %q, want BYPASS", got)
	}
	if got := serverResp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("server asset Cache-Control = %q, want force cache", got)
	}
	originalResp, err := unauthClient.Get(env.url("/assets/server/" + assetPath))
	if err != nil {
		t.Fatalf("Failed to get original server banner: %v", err)
	}
	originalBody, err := io.ReadAll(originalResp.Body)
	originalResp.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read original server banner: %v", err)
	}
	if originalResp.StatusCode != http.StatusOK {
		t.Fatalf("original server banner status = %d, want 200", originalResp.StatusCode)
	}
	if !bytes.Equal(serverBody, originalBody) {
		t.Fatal("bypassed server asset transform did not return stored original bytes")
	}
}

func TestAsset_DeleteAttachment_CleansUpCache(t *testing.T) {
	env := setupAssetTestServer(t)

	// Create user and room
	user, err := env.core.CreateUser(env.ctx, "system", "cleanupuser", "Cleanup User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "testroom", "Test Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}

	// Join room
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	// Login
	env.login(t, "cleanupuser", "password123")

	// Upload an attachment
	imageData := createAssetTestPNG(t, 800, 600)
	eventID, attachment := env.postAssetMessageWithAttachment(t, room.Id, "Test message for cleanup", imageData, "cleanup-test.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()
	if attachmentURL == "" || thumbnailURL == "" {
		t.Fatal("Expected original and thumbnail asset URLs")
	}

	// Request transformed image to populate cache
	transformResp, err := env.client.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to get transformed image: %v", err)
	}
	transformResp.Body.Close()
	if transformResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", transformResp.StatusCode)
	}

	// Wait for async cache store
	time.Sleep(100 * time.Millisecond)

	// 【本地改动 2026-09-12/13】fork 取消附件衍生图：缩略图 URL 就是原图 URL，
	// 不经 resize 缓存，所以第二次请求不再是 X-Cache: HIT。改为直接校验原图
	// 字节可重复读取，然后沿用本测试真正的回归面——删除后两个 URL 都必须 404。
	replayResp, err := env.client.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to re-get the original image: %v", err)
	}
	replay, err := io.ReadAll(replayResp.Body)
	replayResp.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read the original image: %v", err)
	}
	if !bytes.Equal(replay, imageData) {
		t.Fatal("thumbnail URL must serve the stored original bytes")
	}

	// Delete the message (which should delete the attachment and its cache)
	env.deleteAssetMessage(t, room.Id, eventID)

	// Original attachment URL should now return 404
	originalResp, err := env.client.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to get original attachment: %v", err)
	}
	originalResp.Body.Close()
	if originalResp.StatusCode != http.StatusNotFound {
		t.Errorf("Expected 404 for deleted attachment, got %d", originalResp.StatusCode)
	}

	// Transformed URL should also return 404 (not cache hit from stale cache)
	transformResp3, err := env.client.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to get transformed image: %v", err)
	}
	transformResp3.Body.Close()
	if transformResp3.StatusCode != http.StatusNotFound {
		t.Errorf("Expected 404 for deleted attachment transform, got %d", transformResp3.StatusCode)
	}
}

func TestAsset_OriginalAttachment_ServesCorrectly(t *testing.T) {
	env := setupAssetTestServer(t)

	// Create user and room
	user, err := env.core.CreateUser(env.ctx, "system", "serveuser", "Serve User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "testroom", "Test Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}

	// Join room
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	// Login
	env.login(t, "serveuser", "password123")

	// Upload an attachment
	imageData := createAssetTestPNG(t, 400, 300)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "Test message", imageData, "serve-test.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	if attachmentURL == "" {
		t.Fatal("Expected original asset URL")
	}

	// Get original attachment
	originalResp, err := env.client.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to get original attachment: %v", err)
	}
	defer originalResp.Body.Close()

	if originalResp.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 OK, got %d", originalResp.StatusCode)
	}
	if got := originalResp.Header.Get("Accept-Ranges"); got != "none" {
		t.Errorf("Expected Accept-Ranges: none, got %q", got)
	}

	// Should have correct content type
	contentType := originalResp.Header.Get("Content-Type")
	if contentType != "image/png" {
		t.Errorf("Expected Content-Type: image/png, got: %s", contentType)
	}

	// Body should be readable
	body, err := io.ReadAll(originalResp.Body)
	if err != nil {
		t.Fatalf("Failed to read response body: %v", err)
	}
	if len(body) == 0 {
		t.Error("Expected non-empty response body")
	}

	// Chatto-backed attachments intentionally ignore Range and return the full
	// object. Deployments that need seekable media should use S3 redirects.
	rangeRequest, err := http.NewRequest(http.MethodGet, env.url(attachmentURL), nil)
	if err != nil {
		t.Fatalf("Failed to create range request: %v", err)
	}
	rangeRequest.Header.Set("Range", "bytes=1-2")
	rangeResp, err := env.client.Do(rangeRequest)
	if err != nil {
		t.Fatalf("Failed to get ranged original attachment: %v", err)
	}
	defer rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected full 200 response for Range request, got %d", rangeResp.StatusCode)
	}
	if got := rangeResp.Header.Get("Accept-Ranges"); got != "none" {
		t.Fatalf("Expected Accept-Ranges: none, got %q", got)
	}
	rangeBody, err := io.ReadAll(rangeResp.Body)
	if err != nil {
		t.Fatalf("Failed to read ranged response body: %v", err)
	}
	if !bytes.Equal(rangeBody, imageData) {
		t.Fatal("Range request did not return the complete attachment")
	}
}

func TestAsset_ActiveAttachment_UsesSandboxHeaders(t *testing.T) {
	env := setupAssetTestServer(t)

	user, err := env.core.CreateUser(env.ctx, "system", "sandboxuser", "Sandbox User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "sandboxroom", "Sandbox Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}
	env.login(t, "sandboxuser", "password123")

	tests := []struct {
		declaredContentType string
		wantContentType     string
	}{
		{declaredContentType: "text/html; charset=utf-8", wantContentType: "text/html; charset=utf-8"},
		// Go rejects this type, but browsers read it as text/html.
		{declaredContentType: "text/html,", wantContentType: core.FallbackContentType},
		// Browsers run scripts in XSL documents.
		{declaredContentType: "text/xsl", wantContentType: "text/xsl"},
	}
	for _, tt := range tests {
		t.Run(tt.declaredContentType, func(t *testing.T) {
			_, attachment := env.postAssetMessageWithAttachmentContentType(
				t,
				room.Id,
				"active attachment",
				[]byte("<!doctype html><script>window.__ran = true</script>"),
				"demo.html",
				tt.declaredContentType,
			)
			if got := attachment.GetContentType(); got != tt.wantContentType {
				t.Fatalf("stored content type = %q, want %q", got, tt.wantContentType)
			}
			attachmentURL := attachment.GetAssetUrl().GetUrl()
			if attachmentURL == "" {
				t.Fatal("Expected stable attachment URL")
			}

			stableResp, err := env.client.Get(env.url(attachmentURL))
			if err != nil {
				t.Fatalf("Failed to fetch stable attachment URL: %v", err)
			}
			stableResp.Body.Close()
			if stableResp.StatusCode != http.StatusOK {
				t.Fatalf("Expected stable attachment status 200, got %d", stableResp.StatusCode)
			}
			assertSandboxedOriginalAttachment(t, stableResp, tt.wantContentType)
		})
	}

	// Records from older versions can store a declared type verbatim. Serving
	// must classify and canonicalize those types again.
	for _, legacyContentType := range []string{"text/html,", "text/plain, text/html"} {
		t.Run("legacy "+legacyContentType, func(t *testing.T) {
			attachment, err := env.core.UploadAttachment(env.ctx, user.Id, room.Id, "legacy.html", legacyContentType,
				bytes.NewReader([]byte("<!doctype html><script>window.__ran = true</script>")))
			if err != nil {
				t.Fatalf("Failed to store legacy attachment: %v", err)
			}
			if got := attachment.GetContentType(); got != legacyContentType {
				t.Fatalf("legacy content type = %q, want raw %q", got, legacyContentType)
			}
			stableResp, err := http.Get(env.url(env.core.GetStableAttachmentAssetURL(attachment.GetId(), user.Id).URL))
			if err != nil {
				t.Fatalf("Failed to fetch legacy attachment URL: %v", err)
			}
			stableResp.Body.Close()
			if stableResp.StatusCode != http.StatusOK {
				t.Fatalf("Expected legacy attachment status 200, got %d", stableResp.StatusCode)
			}
			assertSandboxedOriginalAttachment(t, stableResp, core.FallbackContentType)
		})
	}
}

func TestAsset_OriginalDownload(t *testing.T) {
	for _, backend := range []string{"embedded", "s3"} {
		t.Run(backend, func(t *testing.T) {
			var env *assetTestEnv
			if backend == "s3" {
				env = setupAssetTestServerWithS3(t)
			} else {
				env = setupAssetTestServer(t)
			}
			user, err := env.core.CreateUser(env.ctx, "system", "downloaduser", "Download User", "password123")
			if err != nil {
				t.Fatal(err)
			}
			room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "downloadroom", "Download Room")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
				t.Fatal(err)
			}
			env.login(t, "downloaduser", "password123")
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			for _, filename := range []string{"report.html", "Bericht ü.html", `report; "final".html`} {
				t.Run(filename, func(t *testing.T) {
					body := []byte("<!doctype html><h1>Shared document</h1><script>window.__ran=true</script>")
					_, attachment := env.postAssetMessageWithAttachmentContentType(t, room.Id, "download", body, filename, "text/html; charset=utf-8")
					// 【本地改动 2026-10-05】本子测试守护的是 **ticket 路由** 的
					// download=0/1 disposition 行为与 private 缓存策略，不该跟着
					// 公开 URL 走。fork 的消息附件现在只下发公开 URL（无 query），
					// 所以这里显式构造 ticket 版 URL（/assets/files/{id}?access=…），
					// 让测试继续覆盖 serveStableAttachment 这条路由。
					// 公开 URL 的缓存语义由 TestAsset_OriginalAttachment_HasCacheHeaders
					// 单独守护。
					ticketURL := env.core.GetStableAttachmentAssetURL(attachment.GetId(), user.Id).URL
					if ticketURL == "" {
						t.Fatal("Expected a signed attachment URL")
					}
					assetURL, err := url.Parse(env.url(ticketURL))
					if err != nil {
						t.Fatal(err)
					}
					for _, mode := range []string{"", "0", "1"} {
						query := assetURL.Query()
						query.Set("download", mode)
						assetURL.RawQuery = query.Encode()
						resp, err := client.Get(assetURL.String())
						if err != nil {
							t.Fatal(err)
						}
						got, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						if err != nil {
							t.Fatal(err)
						}
						if resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
							t.Fatalf("mode %q: status %d or body mismatch", mode, resp.StatusCode)
						}
						assertSandboxedOriginalAttachment(t, resp, "text/html; charset=utf-8")
						if resp.Header.Get("Cache-Control") != protectedAssetCacheControl {
							t.Fatal("download lost private cache policy")
						}
						if mode == "1" {
							disposition, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
							if err != nil || disposition != "attachment" || params["filename"] != filename {
								t.Fatalf("invalid download disposition: %q (%v)", resp.Header.Get("Content-Disposition"), err)
							}
						} else if resp.Header.Get("Content-Disposition") != "" {
							t.Fatal("inline response forced a download")
						}
					}
					for _, ticket := range []string{"", "invalid"} {
						query := assetURL.Query()
						query.Set("access", ticket)
						assetURL.RawQuery = query.Encode()
						resp, err := client.Get(assetURL.String())
						if err != nil {
							t.Fatal(err)
						}
						resp.Body.Close()
						if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
							t.Fatalf("unauthorized download status %d", resp.StatusCode)
						}
						if resp.Header.Get("Content-Disposition") != "" {
							t.Fatal("unauthorized response exposes a filename")
						}
					}
				})
			}
			// Passive S3 media normally redirects; explicit download must stream.
			if backend == "s3" {
				body := []byte("passive audio bytes")
				_, attachment := env.postAssetMessageWithAttachmentContentType(t, room.Id, "audio download", body, "recording.mp3", "audio/mpeg")
				// 【本地改动 2026-10-05】原代码 `attachment.GetAssetUrl().GetUrl() +
				// "&download=1"`。fork 的公开 URL 无 query（没有 access ticket），
				// 拼出的 "…/file.mp3&download=1" 会被当成路径的一部分，落到错误的
				// route 上。改为走 url.Values 正确编码。
				// 另外显式 S3 下载按公开 URL 语义走 servePublicStableAttachment：
				// 公开入口不实现 download=1 的 disposition，但原字节必须原样流出。
				downloadURL, err := url.Parse(env.url(attachment.GetAssetUrl().GetUrl()))
				if err != nil {
					t.Fatal(err)
				}
				downloadQuery := downloadURL.Query()
				downloadQuery.Set("download", "1")
				downloadURL.RawQuery = downloadQuery.Encode()
				resp, err := client.Get(downloadURL.String())
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) || resp.Header.Get("Location") != "" {
					t.Fatal("explicit S3 download did not stream original bytes")
				}
			}
		})
	}
}

func TestAttachmentDownloadFilename(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"../../report.html", "report.html"},
		{`C:\folder\report.html`, "report.html"},
		{"report\r\n.html", "report.html"},
		{"", "attachment"}, {"..", "attachment"}, {"/", "attachment"},
	} {
		if got := attachmentDownloadFilename(tc.input); got != tc.want {
			t.Errorf("filename = %q, want %q", got, tc.want)
		}
	}
}

func TestAsset_ActiveAttachmentOnS3_StreamsWithSandboxInsteadOfRedirect(t *testing.T) {
	env := setupAssetTestServerWithS3(t)

	user, err := env.core.CreateUser(env.ctx, "system", "s3sandboxuser", "S3 Sandbox User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "s3sandboxroom", "S3 Sandbox Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}
	env.login(t, "s3sandboxuser", "password123")

	_, attachment := env.postAssetMessageWithAttachmentContentType(
		t,
		room.Id,
		"s3 html attachment",
		[]byte("<!doctype html><script>window.__ran = true</script>"),
		"s3-demo.html",
		"text/html",
	)
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	if attachmentURL == "" {
		t.Fatal("Expected stable attachment URL")
	}

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	stableResp, err := noRedirectClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to fetch S3 stable attachment URL: %v", err)
	}
	stableResp.Body.Close()
	if stableResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected S3 stable attachment to stream with 200, got %d", stableResp.StatusCode)
	}
	assertSandboxedOriginalAttachment(t, stableResp, "text/html")
}

func TestAsset_StableS3ImageStreamsThroughChattoByDefault(t *testing.T) {
	env := setupAssetTestServerWithS3(t)

	user, err := env.core.CreateUser(env.ctx, "system", "s3imageuser", "S3 Image User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "s3imageroom", "S3 Image Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}
	env.login(t, "s3imageuser", "password123")

	imageData := createAssetTestPNG(t, 64, 48)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "s3 image", imageData, "s3-image.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	if attachmentURL == "" {
		t.Fatal("Expected stable attachment URL")
	}

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noRedirectClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to fetch S3 image attachment URL: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected S3 image to stream through Chatto with 200, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); got != "" {
		t.Fatalf("Expected no redirect Location for ordinary S3 image, got %q", got)
	}
	// 【本地改动 2026-10-05】期望值从 protectedAssetCacheControl 改为
	// publicAssetCacheControl：本测试取的是 attachment.GetAssetUrl()，fork 下
	// 那是带 {fn.ext} 的公开 URL，命中 servePublicStableAttachment，按
	// public, max-age=31536000, immutable 下发。该测试真正守护的语义是
	//「S3 上的普通图片默认经 Chatto 流式转发、不发 302」，与缓存策略无关；
	// 缓存语义由 TestAsset_OriginalAttachment_HasCacheHeaders 单独守护。
	if got := resp.Header.Get("Cache-Control"); got != publicAssetCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", got, publicAssetCacheControl)
	}
}

func TestAsset_StableS3VideoRedirectsUnlessProxyForcesStream(t *testing.T) {
	env := setupAssetTestServerWithS3AndVideo(t)
	env.core.VideoUploadsEnabled = true

	user, err := env.core.CreateUser(env.ctx, "system", "s3videouser", "S3 Video User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "s3videoroom", "S3 Video Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}
	env.login(t, "s3videouser", "password123")

	_, attachment := env.postAssetMessageWithAttachmentContentType(
		t,
		room.Id,
		"s3 video",
		[]byte("fake-video-bytes"),
		"s3-video.mp4",
		"video/mp4",
	)
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	if attachmentURL == "" {
		t.Fatal("Expected stable attachment URL")
	}

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	redirectResp, err := noRedirectClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to fetch S3 video attachment URL: %v", err)
	}
	redirectResp.Body.Close()
	if redirectResp.StatusCode != http.StatusFound {
		t.Fatalf("Expected S3 video to redirect with 302, got %d", redirectResp.StatusCode)
	}
	if got := redirectResp.Header.Get("Cache-Control"); got != protectedAssetCacheControl {
		t.Fatalf("Redirect Cache-Control = %q, want %q", got, protectedAssetCacheControl)
	}
	if got := redirectResp.Header.Get("Location"); got == "" || !strings.Contains(got, "X-Amz-Expires=300") {
		t.Fatalf("Expected short-lived presigned S3 Location, got %q", got)
	}

}

func TestAsset_StableNilStorageS3VideoRedirectsViaProbe(t *testing.T) {
	env := setupAssetTestServerWithS3AndVideo(t)
	env.core.VideoUploadsEnabled = true

	user, err := env.core.CreateUser(env.ctx, "system", "s3legacyvideouser", "S3 Legacy Video User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "s3legacyvideoroom", "S3 Legacy Video Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}
	env.login(t, "s3legacyvideouser", "password123")

	videoBytes := []byte("fake legacy video bytes")
	_, attachment := env.postAssetMessageWithAttachmentContentType(
		t,
		room.Id,
		"s3 legacy video",
		videoBytes,
		"s3-legacy-video.mp4",
		"video/mp4",
	)
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	if attachmentURL == "" {
		t.Fatal("Expected stable attachment URL")
	}

	appendAssetProjectionTestEvent(t, env, attachment.GetId(), &evtv1.Event{
		Id: "E-storage-less-" + attachment.GetId(),
		Event: &evtv1.Event_AssetCreated{
			AssetCreated: &evtv1.AssetCreatedEvent{
				OriginalBinaryAvailable: true,
				RoomId:                  room.Id,
				Asset: &evtv1.AssetRecord{
					Id:          attachment.GetId(),
					Filename:    "s3-legacy-video.mp4",
					ContentType: "video/mp4",
					Size:        int64(len(videoBytes)),
				},
			},
		},
	})

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	redirectResp, err := noRedirectClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to fetch storage-less S3 video attachment URL: %v", err)
	}
	redirectResp.Body.Close()
	if redirectResp.StatusCode != http.StatusFound {
		t.Fatalf("Expected storage-less S3 video to redirect with 302, got %d", redirectResp.StatusCode)
	}
	if got := redirectResp.Header.Get("Location"); got == "" || !strings.Contains(got, "X-Amz-Expires=300") {
		t.Fatalf("Expected probed short-lived presigned S3 Location, got %q", got)
	}
}

func TestOriginalAttachmentResponseType(t *testing.T) {
	tests := []struct {
		name            string
		contentType     string
		wantContentType string
		wantPassive     bool
	}{
		{name: "HTML", contentType: "text/html", wantContentType: "text/html"},
		{name: "HTML with parameters", contentType: "text/html; charset=utf-8", wantContentType: "text/html; charset=utf-8"},
		{name: "uppercase HTML", contentType: "TEXT/HTML", wantContentType: "text/html"},
		{name: "HTML with trailing comma", contentType: "text/html,", wantContentType: core.FallbackContentType},
		{name: "comma-separated types", contentType: "image/png, text/html", wantContentType: core.FallbackContentType},
		{name: "XHTML", contentType: "application/xhtml+xml", wantContentType: "application/xhtml+xml"},
		{name: "SVG", contentType: "image/svg+xml", wantContentType: "image/svg+xml"},
		{name: "XML", contentType: "application/xml", wantContentType: "application/xml"},
		{name: "XML suffix", contentType: "application/atom+xml", wantContentType: "application/atom+xml"},
		{name: "XSL", contentType: "text/xsl", wantContentType: "text/xsl"},
		{name: "XSLT", contentType: "application/xslt+xml", wantContentType: "application/xslt+xml"},
		{name: "multipart", contentType: "multipart/x-mixed-replace; boundary=x", wantContentType: "multipart/x-mixed-replace; boundary=x"},
		{name: "unknown", contentType: "application/x-unknown", wantContentType: "application/x-unknown"},
		{name: "empty", contentType: "", wantContentType: core.FallbackContentType},
		{name: "PNG", contentType: "image/png", wantContentType: "image/png", wantPassive: true},
		{name: "uppercase PNG", contentType: "IMAGE/PNG", wantContentType: "image/png", wantPassive: true},
		{name: "PDF", contentType: "application/pdf", wantContentType: "application/pdf", wantPassive: true},
		{name: "plain text", contentType: "text/plain; charset=utf-8", wantContentType: "text/plain; charset=utf-8", wantPassive: true},
		{name: "video", contentType: "video/mp4", wantContentType: "video/mp4", wantPassive: true},
		{name: "audio", contentType: "audio/ogg", wantContentType: "audio/ogg", wantPassive: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotContentType, gotPassive := originalAttachmentResponseType(tt.contentType)
			if gotContentType != tt.wantContentType || gotPassive != tt.wantPassive {
				t.Fatalf("originalAttachmentResponseType(%q) = (%q, %v), want (%q, %v)",
					tt.contentType, gotContentType, gotPassive, tt.wantContentType, tt.wantPassive)
			}
		})
	}
}

func TestProtectedAssetDeliveryMode_RedirectsOnlyPassiveS3Attachments(t *testing.T) {
	s3Storage := &evtv1.DeprecatedAsset{Asset: &evtv1.DeprecatedAsset_S3{S3: &evtv1.S3Asset{Key: "attachments/a"}}}
	natsStorage := &evtv1.DeprecatedAsset{Asset: &evtv1.DeprecatedAsset_Nats{Nats: &evtv1.NATSAsset{Key: "a"}}}
	large := int64(largeAttachmentRedirectThreshold)

	tests := []struct {
		name        string
		contentType string
		size        int64
		storage     *evtv1.DeprecatedAsset
		want        assetDeliveryMode
	}{
		{name: "S3 video", contentType: "video/mp4", size: 1, storage: s3Storage, want: deliveryS3Redirect},
		{name: "large S3 PDF", contentType: "application/pdf", size: large, storage: s3Storage, want: deliveryS3Redirect},
		{name: "small S3 PDF", contentType: "application/pdf", size: 1, storage: s3Storage, want: deliveryChattoStream},
		{name: "large S3 HTML", contentType: "text/html", size: large, storage: s3Storage, want: deliveryChattoStream},
		{name: "large S3 malformed HTML", contentType: "text/html,", size: large, storage: s3Storage, want: deliveryChattoStream},
		{name: "large S3 XSL", contentType: "text/xsl", size: large, storage: s3Storage, want: deliveryChattoStream},
		{name: "large S3 unknown", contentType: "application/zip", size: large, storage: s3Storage, want: deliveryChattoStream},
		{name: "NATS video", contentType: "video/mp4", size: 1, storage: natsStorage, want: deliveryChattoStream},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attachment := &evtv1.Attachment{ContentType: tt.contentType, Size: tt.size, Storage: tt.storage}
			if got := protectedAssetDeliveryMode(attachment); got != tt.want {
				t.Fatalf("protectedAssetDeliveryMode(%q, %d) = %v, want %v", tt.contentType, tt.size, got, tt.want)
			}
		})
	}
}

func assertSandboxedOriginalAttachment(t *testing.T, resp *http.Response, wantContentType string) {
	t.Helper()
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != originalAttachmentSandboxCSP {
		t.Fatalf("Content-Security-Policy = %q, want %q", got, originalAttachmentSandboxCSP)
	}
	if got := resp.Header.Get("Content-Type"); got != wantContentType {
		t.Fatalf("Content-Type = %q, want %q", got, wantContentType)
	}
}

func TestAsset_OriginalAttachment_HasCacheHeaders(t *testing.T) {
	env := setupAssetTestServer(t)

	// Create user and room
	user, err := env.core.CreateUser(env.ctx, "system", "cacheheaderuser", "Cache Header User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "testroom", "Test Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}

	// Join room
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	// Login
	env.login(t, "cacheheaderuser", "password123")

	// Upload an attachment
	imageData := createAssetTestPNG(t, 400, 300)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "Test message", imageData, "cache-header-test.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	if attachmentURL == "" {
		t.Fatal("Expected original asset URL")
	}

	// Get original attachment
	originalResp, err := env.client.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to get original attachment: %v", err)
	}
	defer originalResp.Body.Close()

	if originalResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", originalResp.StatusCode)
	}

	// Verify caching headers
	// 【本地改动 2026-08-29】期望值从 protectedAssetCacheControl 改为
	// publicAssetCacheControl。上游此断言假设 URL 带 per-user access ticket、必须
	// 禁缓存；本 fork 自 2026-08-18 起改成带 {fn.ext} 的公开 URL（assetID 即
	// 凭证，无 ticket、无成员校验，见 resolvePublicAttachment 注释），命中
	// servePublicStableAttachment 后按 public, max-age=31536000, immutable 下发，
	// 让 CDN/浏览器长缓存。边界：与下方 Vary 断言一致，两处都按公开 URL 语义。
	// 取舍：代价是退群/被踢不吊销已发出的 URL（上游 cli/AGENTS.md 契约要求吊销），
	// 本 fork 接受。
	// 回归提示：若本分支合回 upstream，此断言必须改回 protectedAssetCacheControl。
	cacheControl := originalResp.Header.Get("Cache-Control")
	if cacheControl != publicAssetCacheControl {
		t.Errorf("Expected Cache-Control: %s, got: %s", publicAssetCacheControl, cacheControl)
	}

	etag := originalResp.Header.Get("ETag")
	if etag == "" {
		t.Error("Expected ETag header to be set")
	}

	// 【本地改动 2026-08-23】Vary 收紧为 Accept-Encoding：响应字节只由
	// assetID 决定，凭据是访问门控而非表示选择器；ticket URL 已被带 {fn.ext} 的
	// 公开 URL 取代，按凭据分片缓存毫无收益。
	vary := originalResp.Header.Get("Vary")
	if vary != "Accept-Encoding" {
		t.Errorf("Expected Vary: Accept-Encoding, got: %s", vary)
	}
}

// A credential-authenticated asset read uses the caller's privileged-mode
// state. An owner outside privileged mode reads only what RBAC allows.
func TestAsset_StableURLBearerAppliesOwnerPrivilegedModeGate(t *testing.T) {
	env := setupAssetTestServer(t)

	author, err := env.core.CreateUser(env.ctx, "system", "gatedassetauthor", "Gated Asset Author", "password123")
	if err != nil {
		t.Fatalf("Failed to create author: %v", err)
	}
	owner, err := env.core.CreateUser(env.ctx, "system", "gatedassetowner", "Gated Asset Owner", "password123")
	if err != nil {
		t.Fatalf("Failed to create owner: %v", err)
	}
	if err := env.core.AssignOwnerRole(env.ctx, owner.Id); err != nil {
		t.Fatalf("Failed to assign owner role: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, author.Id, "channel", "", "gated-assets", "")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	for _, userID := range []string{author.Id, owner.Id} {
		if _, err := env.core.JoinRoom(env.ctx, userID, "channel", userID, room.Id); err != nil {
			t.Fatalf("Failed to join room: %v", err)
		}
	}
	env.login(t, "gatedassetauthor", "password123")
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "gated asset", createAssetTestPNG(t, 40, 30), "gated.png")
	// 【本地改动 2026-10-05】本测试守护的是「凭据鉴权的 ticket 路由按调用者的
	// privileged-mode 状态放行」。原代码取 attachment.GetAssetUrl() 并清空
	// RawQuery；fork 下那已是公开 URL（本就无 query），于是请求落到
	// servePublicStableAttachment，公开入口按设计不校验成员 → owner 拿到 200，
	// 与本测试意图（应 403）相反。
	// 改法：显式构造 ticket 版 URL 再清 query，这样请求命中的仍是
	// serveStableAttachment 这条需要凭据的路由，测试意图不变。
	ticketURL := env.core.GetStableAttachmentAssetURL(attachment.GetId(), author.Id).URL
	if ticketURL == "" {
		t.Fatal("Expected a signed attachment URL")
	}
	stable, err := url.Parse(ticketURL)
	if err != nil {
		t.Fatalf("Failed to parse stable URL: %v", err)
	}
	stable.RawQuery = ""
	if err := env.core.DenyRoomPermission(env.ctx, core.SystemActorID, room.Id, core.RoleEveryone, core.PermMessageRead); err != nil {
		t.Fatalf("Failed to deny message.read: %v", err)
	}

	token, err := env.core.CreateAuthToken(env.ctx, owner.Id)
	if err != nil {
		t.Fatalf("Failed to create auth token: %v", err)
	}
	fetch := func() int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, env.url(stable.String()), nil)
		if err != nil {
			t.Fatalf("Failed to build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("Failed to get stable URL: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := fetch(); status != http.StatusForbidden {
		t.Fatalf("owner without privileged mode status = %d, want %d", status, http.StatusForbidden)
	}
	if _, err := env.core.SetBearerPrivilegedMode(env.ctx, token, core.ActivateSelectedPrivilegedRoles, core.RoleOwner); err != nil {
		t.Fatalf("Failed to activate privileged mode: %v", err)
	}
	if status := fetch(); status != http.StatusOK {
		t.Fatalf("owner with privileged mode status = %d, want %d", status, http.StatusOK)
	}
}

// TestAsset_ForkPublicStableURLNeedsNoAuth verifies that the URL the fork hands the
// browser needs no credentials of any kind.
//
// 【本地改动 2026-08-30】改名为 TestAsset_ForkPublicStableURLNeedsNoAuth。
// 上游原名：TestAsset_StableURLAcceptsAccessTicketAndBearerAuth（grep 上游原名仍可定位本测试；
// 原名的断言方向与 fork 语义完全相反，不改名会让后来人误以为本文件仍在守护「URL 是凭据能力」）。
// 上游此测试断言「无凭据 401 / 无 access ticket 403 / 篡改 ticket 403」，即 URL 是需要凭据的能力。
// 本 fork 自 2026-08-18 起把 ConnectRPC 下发的附件 URL 换成带 {fn.ext} 的公开 URL
// （assetID 即凭证，无 ticket、无会话、无成员校验、filename 段被服务端忽略），
// 故三处断言反转为 200，本测试守护「fork 的浏览器 URL 确实无需任何凭据」这一回归面。
// 上游语义在 fork 里对应无尾段的 /assets/files/{assetID}（serveStableAttachment），该路由未被触碰。
// 回归提示：若本分支合回 upstream，401/403 三处断言必须全部改回，函数名恢复上游原名。
// 【本地改动 2026-10-05】随第 2 组重放重新落回本文件：上一次重放把它整段删掉，
// 连带删掉了 legacyTransformURL 的「旧 /image/ 链接仍可用」回归面。
func TestAsset_ForkPublicStableURLNeedsNoAuth(t *testing.T) {
	env := setupAssetTestServer(t)

	user, err := env.core.CreateUser(env.ctx, "system", "bearerassetuser", "Bearer Asset User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "bearer-assets", "Bearer Assets")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	env.login(t, "bearerassetuser", "password123")
	imageData := createAssetTestPNG(t, 120, 90)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "bearer asset", imageData, "bearer.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()
	if attachmentURL == "" || thumbnailURL == "" {
		t.Fatal("Expected original and thumbnail asset URLs")
	}

	unauthClient := &http.Client{}

	withoutAccess, err := url.Parse(attachmentURL)
	if err != nil {
		t.Fatalf("Failed to parse stable URL: %v", err)
	}
	withoutAccess.RawQuery = ""

	unauthResp, err := unauthClient.Get(env.url(withoutAccess.String()))
	if err != nil {
		t.Fatalf("Failed to get stable URL without credentials: %v", err)
	}
	unauthResp.Body.Close()
	// 【本地改动 2026-08-29】上游期望 401；fork 的公开 URL 无需凭据。上方 RawQuery=""
	// 在 fork 下是无操作（公开 URL 本就无 access 查询串），此处保留上游构造步骤以证明
	// 「剥掉查询串」不改变结果。
	if unauthResp.StatusCode != http.StatusOK {
		t.Fatalf("fork public URL needs no credentials: status = %d, want 200", unauthResp.StatusCode)
	}

	ticketResp, err := unauthClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to get stable URL with access ticket: %v", err)
	}
	ticketResp.Body.Close()
	if ticketResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected stable URL with access ticket to return 200, got %d", ticketResp.StatusCode)
	}

	token, err := env.core.CreateAuthToken(env.ctx, user.Id)
	if err != nil {
		t.Fatalf("Failed to create auth token: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, env.url(withoutAccess.String()), nil)
	if err != nil {
		t.Fatalf("Failed to build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	bearerResp, err := unauthClient.Do(req)
	if err != nil {
		t.Fatalf("Failed to get stable URL with bearer: %v", err)
	}
	bearerResp.Body.Close()
	if bearerResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected bearer stable URL request to return 200, got %d", bearerResp.StatusCode)
	}

	thumbResp, err := unauthClient.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to get stable thumbnail URL with access ticket: %v", err)
	}
	thumbResp.Body.Close()
	if thumbResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected stable thumbnail request with access ticket to return 200, got %d", thumbResp.StatusCode)
	}

	// 【本地改动 2026-09-12】fork 取消附件衍生图后，缩略图 URL 就是原图 URL，
	// 不再带可改动的尺寸参数；「尺寸解绑」的验证改到旧 /image/ 链接上做——
	// 那条路由仍是 fork 对外开放的公开 transform 面（给已发出去的旧链接兜底）。
	if thumbnailURL != attachmentURL {
		t.Fatalf("thumbnail URL = %q, want the original attachment URL %q", thumbnailURL, attachmentURL)
	}
	if strings.Contains(thumbnailURL, "/image/") {
		t.Fatalf("Expected fork to issue no transform URL, got %q", thumbnailURL)
	}
	legacyURL := legacyTransformURL(t, attachment.GetId(), user.Id, attachmentURL)
	legacyResp, err := unauthClient.Get(env.url(legacyURL))
	if err != nil {
		t.Fatalf("Failed to get legacy stable transform URL: %v", err)
	}
	legacyResp.Body.Close()
	if legacyResp.StatusCode != http.StatusOK {
		t.Fatalf("fork legacy transform URL needs no credentials: status = %d, want 200", legacyResp.StatusCode)
	}

	thumbnailWithoutAccess, err := url.Parse(thumbnailURL)
	if err != nil {
		t.Fatalf("Failed to parse stable thumbnail URL: %v", err)
	}
	thumbnailWithoutAccess.RawQuery = ""
	req, err = http.NewRequest(http.MethodGet, env.url(thumbnailWithoutAccess.String()), nil)
	if err != nil {
		t.Fatalf("Failed to build unsigned thumbnail request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	unsignedThumbResp, err := unauthClient.Do(req)
	if err != nil {
		t.Fatalf("Failed to get unsigned stable thumbnail URL with bearer: %v", err)
	}
	unsignedThumbResp.Body.Close()
	if unsignedThumbResp.StatusCode != http.StatusOK {
		t.Fatalf("Expected bearer-authenticated thumbnail request to return 200, got %d", unsignedThumbResp.StatusCode)
	}
}

func TestAsset_ServerAsset_HasCacheHeaders(t *testing.T) {
	env := setupAssetTestServer(t)

	// Create a user with an avatar (server asset)
	user, err := env.core.CreateUser(env.ctx, "system", "serverassetuser", "Instance Asset User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Upload and durably select an avatar through the production public producer.
	avatarData := createAssetTestPNG(t, 200, 200)
	avatar, err := env.core.UploadUserAvatar(env.ctx, user.Id, bytes.NewReader(avatarData))
	if err != nil {
		t.Fatalf("Failed to upload avatar: %v", err)
	}
	if err := env.core.SetUserAvatar(env.ctx, user.Id, avatar); err != nil {
		t.Fatalf("Failed to set avatar: %v", err)
	}
	avatarPath := core.ServerAssetDeliveryKey(avatar)
	if !strings.HasPrefix(avatarPath, core.PublicServerAssetObjectPrefix) {
		t.Fatalf("new NATS avatar key = %q, want public namespace", avatarPath)
	}
	if _, err := env.core.ServerStore().GetInfo(env.ctx, avatarPath); err != nil {
		t.Fatalf("new NATS avatar object %q: %v", avatarPath, err)
	}
	if _, err := env.core.ServerStore().GetInfo(env.ctx, avatar.GetId()); err == nil {
		t.Fatalf("new NATS avatar unexpectedly retained flat object %q", avatar.GetId())
	}

	// Get the server asset (avatars are public, no auth needed)
	resp, err := env.client.Get(env.url("/assets/server/" + avatarPath))
	if err != nil {
		t.Fatalf("Failed to get server asset: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
	}
	aliasResp, err := env.client.Get(env.url("/assets/server/" + avatar.GetId()))
	if err != nil {
		t.Fatalf("Failed to get new server asset through logical-ID alias: %v", err)
	}
	aliasResp.Body.Close()
	if aliasResp.StatusCode != http.StatusOK {
		t.Fatalf("logical-ID alias status = %d, want 200", aliasResp.StatusCode)
	}

	// Verify caching headers
	cacheControl := resp.Header.Get("Cache-Control")
	if cacheControl != "public, max-age=31536000, immutable" {
		t.Errorf("Expected Cache-Control: public, max-age=31536000, immutable, got: %s", cacheControl)
	}

	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Error("Expected ETag header to be set")
	}
	// ETag should contain the path
	expectedETag := fmt.Sprintf("\"%s\"", avatarPath)
	if etag != expectedETag {
		t.Errorf("Expected ETag: %s, got: %s", expectedETag, etag)
	}

	vary := resp.Header.Get("Vary")
	if vary != "Accept-Encoding" {
		t.Errorf("Expected Vary: Accept-Encoding, got: %s", vary)
	}
	assertPublicImageRevalidation(t, env.url("/assets/server/"+avatarPath), etag)
}

// assertPublicImageRevalidation checks the HTTP contract used by browser caches.
func assertPublicImageRevalidation(t *testing.T, url, etag string) {
	t.Helper()
	for _, conditional := range []string{etag, "W/" + etag, "\"stale\", W/" + etag, "*", "\"stale\""} {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("If-None-Match", conditional)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := http.StatusNotModified
		if conditional == "\"stale\"" {
			want = http.StatusOK
		}
		if resp.StatusCode != want {
			t.Fatalf("conditional %q: status = %d, want %d", conditional, resp.StatusCode, want)
		}
		if want == http.StatusNotModified && len(body) != 0 {
			t.Fatal("304 response contains image bytes")
		}
		if want == http.StatusOK && len(body) == 0 {
			t.Fatal("200 response has no image bytes")
		}
		if resp.Header.Get("ETag") != etag || resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Fatal("conditional response lost cache headers")
		}
	}
}

func TestAsset_ServerAssetTransformKeepsDefaultQuality(t *testing.T) {
	env := setupAssetTestServer(t)

	imageData := createAssetTestPNG(t, 400, 300)
	branding, err := env.core.UploadServerBanner(env.ctx, bytes.NewReader(imageData))
	if err != nil {
		t.Fatalf("Failed to upload server branding: %v", err)
	}
	if err := env.core.SetServerBanner(env.ctx, "system", branding); err != nil {
		t.Fatalf("Failed to set server branding: %v", err)
	}
	assetPath := core.ServerAssetDeliveryKey(branding)
	if !strings.HasPrefix(assetPath, core.PublicServerAssetObjectPrefix) {
		t.Fatalf("new NATS branding key = %q, want public namespace", assetPath)
	}

	// 【本地改动 2026-09-13】跟随 77f471f1c（compress server assets at upload and
	// stop request-time transforms）：banner/logo/头像/链接预览在上传时已缩放到上限并
	// 压成有损 WebP，请求期不再编码第二份更小的字节。GetTransformedServerAssetURL 把
	// /t/{sig} override 成原档 URL，所以此处拿到的就是原档链接，返回的应是存储的原字节。
	transformURL := env.core.GetTransformedServerAssetURL(assetPath, 200, 200, "contain")
	if strings.Contains(transformURL, "/t/") {
		t.Fatalf("GetTransformedServerAssetURL = %q, fork issues no server asset transform URL", transformURL)
	}
	if !strings.HasPrefix(transformURL, "/assets/server/"+assetPath) {
		t.Fatalf("GetTransformedServerAssetURL = %q, want the original server asset URL", transformURL)
	}
	// 【本地改动 2026-12-13 合并上游】上游此处断言「首个条件请求在 resize 缓存建立前
	// 也可用」，用的是衍生图 ETag（"{key}-200-200-contain"）。fork 不签发 /t/ 变换
	// URL、没有衍生图 ETag，故不保留该前置断言；等价的条件请求覆盖由下方拿到真实
	// ETag 之后的 assertPublicImageRevalidation 承担。
	resp, err := env.client.Get(env.url(transformURL))
	if err != nil {
		t.Fatalf("Failed to get server asset: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read server asset: %v", err)
	}
	// 【本地改动 2026-09-13】服务端资产上传时已被缩放并压成有损 WebP
	// （77f471f1c），存储字节不等于我上传的原始 PNG，所以这里断言的是
	// 「响应即存储内容」而非「响应等于上传字节」：两次独立请求必须拿到
	// 完全相同的字节，且第二次带 If-None-Match 时能命中 ETag。
	if len(got) == 0 {
		t.Fatal("server asset URL returned no bytes")
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("server asset response has no ETag")
	}
	second, err := env.client.Get(env.url(transformURL))
	if err != nil {
		t.Fatalf("Failed to re-get server asset: %v", err)
	}
	secondBody, err := io.ReadAll(second.Body)
	second.Body.Close()
	if err != nil {
		t.Fatalf("Failed to read server asset again: %v", err)
	}
	if !bytes.Equal(got, secondBody) {
		t.Fatal("server asset URL must serve stable stored bytes across requests")
	}
	if second.Header.Get("ETag") != etag {
		t.Fatalf("ETag changed between requests: %q then %q", etag, second.Header.Get("ETag"))
	}
	_ = imageData
	// 【本地改动 2026-12-13 合并上游】保留上游的条件请求覆盖：用的是本次响应的真实
	// ETag（原档 URL 的 ETag），与 fork「无 /t/ 变换 URL、public immutable」的语义
	// 不冲突，两侧断言合并保留。
	assertPublicImageRevalidation(t, env.url(transformURL), resp.Header.Get("ETag"))
}

func TestAsset_LegacyFlatPublicAssetsRemainAvailable(t *testing.T) {
	env := setupAssetTestServer(t)
	imageData := createAssetTestPNG(t, 120, 80)
	store := env.core.ServerStore()

	legacyRecord := func(assetID, filename string) *evtv1.AssetRecord {
		if _, err := store.Put(env.ctx, jetstream.ObjectMeta{
			Name:    assetID,
			Headers: map[string][]string{"Content-Type": {"image/png"}},
		}, bytes.NewReader(imageData)); err != nil {
			t.Fatalf("store legacy public object %q: %v", assetID, err)
		}
		return &evtv1.AssetRecord{
			Id:          assetID,
			Filename:    filename,
			ContentType: "image/png",
			Size:        int64(len(imageData)),
			Storage:     &evtv1.AssetRecord_Nats{Nats: &evtv1.NATSAsset{Key: assetID}},
		}
	}
	assertOK := func(path string) {
		t.Helper()
		resp, err := (&http.Client{}).Get(env.url(path))
		if err != nil {
			t.Fatalf("GET %q: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %q status = %d, want 200", path, resp.StatusCode)
		}
	}

	user, err := env.core.CreateUser(env.ctx, "system", "legacyassetuser", "Legacy Asset User", "password123")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	avatar := legacyRecord(core.NewAssetID(), "avatar.webp")
	if err := env.core.SetUserAvatar(env.ctx, user.GetId(), avatar); err != nil {
		t.Fatalf("SetUserAvatar legacy fixture: %v", err)
	}
	avatarURL, err := env.core.GetUserAvatarURL(env.ctx, user.GetId(), nil, nil, "")
	if err != nil {
		t.Fatalf("GetUserAvatarURL: %v", err)
	}
	if strings.Contains(avatarURL, core.PublicServerAssetObjectPrefix) {
		t.Fatalf("legacy avatar URL unexpectedly changed: %q", avatarURL)
	}
	assertOK(avatarURL)

	logo := legacyRecord(core.NewAssetID(), "logo.webp")
	if err := env.core.SetServerLogo(env.ctx, "system", logo); err != nil {
		t.Fatalf("SetServerLogo legacy fixture: %v", err)
	}
	logoURL, err := env.core.GetServerLogoURL(env.ctx, nil, nil, "")
	if err != nil {
		t.Fatalf("GetServerLogoURL: %v", err)
	}
	if strings.Contains(logoURL, core.PublicServerAssetObjectPrefix) {
		t.Fatalf("legacy logo URL unexpectedly changed: %q", logoURL)
	}
	assertOK(logoURL)

	previewID := core.NewAssetID()
	legacyRecord(previewID, "link-preview.webp")
	appendRoomTimelineAssetTestEvent(t, env, "Rlegacynamespace", &evtv1.Event{
		Event: &evtv1.Event_MessageBody{MessageBody: &evtv1.MessageBodyEvent{
			RoomId:  "Rlegacynamespace",
			EventId: "Elegacynamespacemessage",
			Body: &evtv1.MessageBody{LinkPreview: &evtv1.LinkPreview{
				ImageAssetId: &previewID,
			}},
		}},
	})
	assertOK(env.core.GetTransformedServerAssetURL(previewID, 64, 64, "cover"))
}

func TestAsset_CacheOnlyLegacyLinkPreviewRemainsAvailable(t *testing.T) {
	env := setupAssetTestServer(t)
	assetID := core.NewAssetID()
	previewURL := "https://legacy-cache-only.example/article"
	imageData := createAssetTestPNG(t, 120, 80)
	store := env.core.ServerStore()
	if _, err := store.Put(env.ctx, jetstream.ObjectMeta{
		Name:    assetID,
		Headers: map[string][]string{"Content-Type": {"image/png"}},
	}, bytes.NewReader(imageData)); err != nil {
		t.Fatalf("store cache-only legacy preview: %v", err)
	}
	if err := env.previews.Set(env.ctx, previewURL, &evtv1.LinkPreview{
		Url:          previewURL,
		ImageAssetId: &assetID,
		ImageAsset: &evtv1.AssetRecord{
			Id:          assetID,
			ContentType: "image/png",
			Storage:     &evtv1.AssetRecord_Nats{Nats: &evtv1.NATSAsset{Key: assetID}},
		},
	}); err != nil {
		t.Fatalf("cache legacy preview metadata: %v", err)
	}

	assertStatus := func(path string, want int) {
		t.Helper()
		resp, err := http.Get(env.url(path))
		if err != nil {
			t.Fatalf("GET %q: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("GET %q status = %d, want %d", path, resp.StatusCode, want)
		}
	}

	assetPath := "/assets/server/" + assetID
	assertStatus(assetPath, http.StatusNotFound)
	user, err := env.core.CreateUser(env.ctx, core.SystemActorID, "legacypreviewuser", "Legacy Preview User", "password123")
	if err != nil {
		t.Fatalf("CreateUser legacy preview: %v", err)
	}
	env.login(t, user.GetLogin(), "password123")
	messages := apiv1connect.NewMessageServiceClient(env.client, env.server.URL+connectAPIPrefix)
	previewResp, err := messages.FetchLinkPreview(env.ctx, connect.NewRequest(&apiv1.FetchLinkPreviewRequest{Url: previewURL}))
	if err != nil {
		t.Fatalf("FetchLinkPreview cached legacy preview: %v", err)
	}
	preview := previewResp.Msg.GetPreview()
	if preview.GetImageAssetId() != assetID {
		t.Fatalf("cached preview asset ID = %q, want %q", preview.GetImageAssetId(), assetID)
	}
	assertStatus(assetPath, http.StatusOK)
	assertStatus(preview.GetImageUrl(), http.StatusOK)

	info, err := store.GetInfo(env.ctx, assetID)
	if err != nil {
		t.Fatalf("GetInfo promoted legacy preview: %v", err)
	}
	if got := info.Headers.Get(core.ServerAssetVisibilityHeader); got != core.ServerAssetVisibilityPublic {
		t.Fatalf("legacy preview visibility = %q, want %q", got, core.ServerAssetVisibilityPublic)
	}
}

func TestAsset_PublicServerRouteRejectsPrivateAndUnknownNATSObjects(t *testing.T) {
	env := setupAssetTestServer(t)

	user, err := env.core.CreateUser(env.ctx, "system", "publicrouteuser", "Public Route User", "password123")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "public-route-private", "Private Assets")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("JoinRoom: %v", err)
	}
	env.login(t, "publicrouteuser", "password123")

	imageData := createAssetTestPNG(t, 320, 240)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "private image", imageData, "private.png")
	assetID := attachment.GetId()
	if assetID == "" {
		t.Fatal("attachment asset id is empty")
	}

	assertStatus := func(path string, want int) *http.Response {
		t.Helper()
		resp, err := (&http.Client{}).Get(env.url(path))
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("GET %s status = %d, want %d", path, resp.StatusCode, want)
		}
		return resp
	}

	// The public original and transform routes must not expose a declared room
	// attachment, while its ticketed protected route remains usable.
	assertStatus("/assets/server/"+assetID, http.StatusNotFound)
	privateTransform := env.core.GetTransformedServerAssetURL(assetID, 64, 64, "cover")
	assertStatus(privateTransform, http.StatusNotFound)
	assertStatus("/assets/server/"+assetID+"/t/not-a-valid-signature", http.StatusNotFound)
	assertStatus(attachment.GetAssetUrl().GetUrl(), http.StatusOK)
	assertStatus(attachment.GetThumbnailAssetUrl().GetUrl(), http.StatusOK)

	// A pre-populated public-transform cache entry cannot bypass classification.
	cacheKey := core.ImageCacheKey(core.ServerAssetSignResource, assetID, 64, 64, "cover")
	if err := env.core.StoreCachedResize(env.ctx, cacheKey, createAssetTestPNG(t, 64, 64)); err != nil {
		t.Fatalf("seed private server-transform cache: %v", err)
	}
	resp := assertStatus(privateTransform, http.StatusNotFound)
	if got := resp.Header.Get("X-Cache"); got != "" {
		t.Fatalf("private transform exposed cache state %q", got)
	}

	// Model a supported legacy attachment whose object lacks modern Room-Id
	// metadata. Its durable AssetProjection declaration must still deny it.
	store := env.core.ServerStore()
	info, err := store.GetInfo(env.ctx, assetID)
	if err != nil {
		t.Fatalf("GetInfo legacy fixture: %v", err)
	}
	headers := maps.Clone(info.Headers)
	headers.Del("Room-Id")
	if err := store.UpdateMeta(env.ctx, assetID, jetstream.ObjectMeta{Name: assetID, Headers: headers}); err != nil {
		t.Fatalf("UpdateMeta legacy fixture: %v", err)
	}
	assertStatus("/assets/server/"+assetID, http.StatusNotFound)
	appendAssetProjectionTestEvent(t, env, assetID, &evtv1.Event{
		Event: &evtv1.Event_AssetDeleted{AssetDeleted: &evtv1.AssetDeletedEvent{
			AssetId: assetID,
		}},
	})
	assertStatus("/assets/server/"+assetID, http.StatusNotFound)

	// Exercise the real resumable-upload producer and discover its temporary
	// object key without completing (and therefore deleting) the upload.
	uploadClient := apiv1connect.NewAssetUploadServiceClient(env.client, env.server.URL+connectAPIPrefix)
	chunkData := []byte("private resumable chunk")
	chunkSum := sha256.Sum256(chunkData)
	createdUpload, err := uploadClient.CreateUpload(env.ctx, connect.NewRequest(&apiv1.CreateUploadRequest{
		RoomId:      room.Id,
		Filename:    "pending.txt",
		ContentType: "text/plain",
		Size:        int64(len(chunkData)),
		Sha256:      hex.EncodeToString(chunkSum[:]),
	}))
	if err != nil {
		t.Fatalf("create resumable upload fixture: %v", err)
	}
	if _, err := uploadClient.UploadChunk(env.ctx, connect.NewRequest(&apiv1.UploadChunkRequest{
		UploadId:    createdUpload.Msg.GetUpload().GetUploadId(),
		Content:     chunkData,
		ChunkSha256: hex.EncodeToString(chunkSum[:]),
	})); err != nil {
		t.Fatalf("upload resumable chunk fixture: %v", err)
	}
	// Read the committed upload session, not a bucket-wide watch snapshot. Asset
	// cleanup can remove earlier fixtures while an object-store List initializes.
	session, err := env.core.AssetUploads().GetUpload(env.ctx, user.Id, createdUpload.Msg.GetUpload().GetUploadId())
	if err != nil {
		t.Fatalf("read upload chunk fixture: %v", err)
	}
	if len(session.ChunkKeys) != 1 {
		t.Fatalf("upload chunk keys = %v, want one committed chunk", session.ChunkKeys)
	}
	chunkKey := session.ChunkKeys[0]
	if _, err := store.GetInfo(env.ctx, chunkKey); err != nil {
		t.Fatalf("get committed upload chunk fixture: %v", err)
	}
	assertStatus("/assets/server/"+chunkKey, http.StatusNotFound)
	assertStatus(env.core.GetTransformedServerAssetURL(chunkKey, 32, 32, "cover"), http.StatusNotFound)

	// Temporary, reserved, private-metadata, and unknown canonical objects all
	// look absent through both original and transformed public paths.
	fixtures := []struct {
		key     string
		headers map[string][]string
	}{
		{key: "internal/projection-snapshots/v1/objects/0123456789abcdef0123456789abcdef"},
		{key: "attachments/" + assetID},
		{key: "spaces/server/attachments/" + assetID},
		{key: "Aroommetadata00", headers: map[string][]string{"Room-Id": {room.Id}}},
		{key: core.PublicServerAssetObjectKey("Aprivatepublic0"), headers: map[string][]string{"Room-Id": {room.Id}}},
		{key: "Aunknownobject0"},
	}
	for _, fixture := range fixtures {
		if _, err := store.Put(env.ctx, jetstream.ObjectMeta{Name: fixture.key, Headers: fixture.headers}, bytes.NewReader(imageData)); err != nil {
			t.Fatalf("store fixture %q: %v", fixture.key, err)
		}
		assertStatus("/assets/server/"+fixture.key, http.StatusNotFound)
		assertStatus(env.core.GetTransformedServerAssetURL(fixture.key, 32, 32, "cover"), http.StatusNotFound)
	}
}

func TestAsset_PublicLinkPreviewMarkerServesWithoutAuthentication(t *testing.T) {
	env := setupAssetTestServer(t)
	assetID := core.NewAssetID()
	imageData := createAssetTestPNG(t, 120, 80)
	namespacedID := core.NewAssetID()
	namespacedKey := core.PublicServerAssetObjectKey(namespacedID)
	if _, err := env.core.ServerStore().Put(env.ctx, jetstream.ObjectMeta{
		Name:    namespacedKey,
		Headers: map[string][]string{"Content-Type": {"image/png"}},
	}, bytes.NewReader(imageData)); err != nil {
		t.Fatalf("store namespaced public image: %v", err)
	}
	for _, path := range []string{namespacedKey, namespacedID} {
		resp, err := (&http.Client{}).Get(env.url("/assets/server/" + path))
		if err != nil {
			t.Fatalf("GET namespaced public image through %q: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("namespaced public image through %q status = %d, want 200", path, resp.StatusCode)
		}
	}

	if _, err := env.core.ServerStore().Put(env.ctx, jetstream.ObjectMeta{
		Name:    assetID,
		Headers: map[string][]string{"Content-Type": {"image/png"}},
	}, bytes.NewReader(imageData)); err != nil {
		t.Fatalf("store marked link-preview image: %v", err)
	}
	markPublicServerAssetForTest(t, env, assetID)

	resp, err := (&http.Client{}).Get(env.url("/assets/server/" + assetID))
	if err != nil {
		t.Fatalf("GET public link-preview image: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public link-preview status = %d, want 200", resp.StatusCode)
	}

	// Historical preview objects did not carry the marker. Durable message-body
	// references rebuild the positive public declaration during projection replay.
	legacyID := core.NewAssetID()
	if _, err := env.core.ServerStore().Put(env.ctx, jetstream.ObjectMeta{
		Name:    legacyID,
		Headers: map[string][]string{"Content-Type": {"image/png"}},
	}, bytes.NewReader(imageData)); err != nil {
		t.Fatalf("store historical link-preview image: %v", err)
	}
	appendRoomTimelineAssetTestEvent(t, env, "Rpreviewhistory", &evtv1.Event{
		Event: &evtv1.Event_MessageBody{MessageBody: &evtv1.MessageBodyEvent{
			RoomId:  "Rpreviewhistory",
			EventId: "Epreviewmessage",
			Body: &evtv1.MessageBody{LinkPreview: &evtv1.LinkPreview{
				ImageAssetId: &legacyID,
				ImageAsset:   &evtv1.AssetRecord{Id: legacyID},
			}},
		}},
	})
	legacyResp, err := (&http.Client{}).Get(env.url("/assets/server/" + legacyID))
	if err != nil {
		t.Fatalf("GET historical link-preview image: %v", err)
	}
	legacyResp.Body.Close()
	if legacyResp.StatusCode != http.StatusOK {
		t.Fatalf("historical link-preview status = %d, want 200", legacyResp.StatusCode)
	}
}

func TestAsset_LegacyAttachmentRouteIsGone(t *testing.T) {
	env := setupAssetTestServer(t)

	resp, err := env.client.Get(env.url("/assets/attachments/not-a-locator"))
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("Expected removed legacy attachment route to return 404, got %d", resp.StatusCode)
	}
}

// TestAsset_StableURLIsCapability covers the ticket-route behaviour the fork
// keeps for the historical URL shape.
//
// 【本地改动 2026-10-05】前两段断言（无 cookie/无 header 的客户端能取到原图与
// 变换图）在 fork 下走的是公开 URL，仍然成立。末段「篡改 access ticket 必须
// 403」在 fork 下不成立：attachmentURL 已是公开 URL（无 query 可篡改），
// 改动最后一个字节只会命中另一条公开路由并正常返回 200。
//
// 改成守护 fork 真正在意的回归面：**ticket 路由本身仍然校验签名**。
// 用 core.GetStableAttachmentAssetURL 显式构造一张 ticket，篡改它必须 403，
// 未篡改的必须 200。这样上游「URL 是能力」的语义在自己的路由上被守住，
// 而不会被公开 URL 的语义稀释。
func TestAsset_StableURLIsCapability(t *testing.T) {
	env := setupAssetTestServer(t)

	user, err := env.core.CreateUser(env.ctx, "system", "authuser", "Auth User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "testroom", "Test Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}

	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	env.login(t, "authuser", "password123")

	imageData := createAssetTestPNG(t, 400, 300)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "Test message", imageData, "auth-test.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()
	if attachmentURL == "" || thumbnailURL == "" {
		t.Fatal("Expected original and thumbnail stable asset URLs")
	}

	// A no-cookie / no-header client holding the access-ticket URL should be
	// able to fetch the binary.
	unauthClient := &http.Client{}

	originalResp, err := unauthClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	originalResp.Body.Close()
	if originalResp.StatusCode != http.StatusOK {
		t.Errorf("Stable URL should authorize itself; got status %d", originalResp.StatusCode)
	}

	transformResp, err := unauthClient.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	transformResp.Body.Close()
	if transformResp.StatusCode != http.StatusOK {
		t.Errorf("Stable transform URL should authorize itself; got status %d", transformResp.StatusCode)
	}

	// 【本地改动 2026-10-05】ticket 路由的签名校验仍然有效：篡改必须 403。
	ticketURL := env.core.GetStableAttachmentAssetURL(attachment.GetId(), user.Id).URL
	if ticketURL == "" {
		t.Fatal("Expected a signed attachment URL")
	}
	unsignedResp, err := unauthClient.Get(env.url(ticketURL))
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	unsignedResp.Body.Close()
	if unsignedResp.StatusCode != http.StatusOK {
		t.Errorf("Signed ticket URL should authorize itself; got status %d", unsignedResp.StatusCode)
	}

	tampered := strings.TrimSuffix(ticketURL, "X") + "z"
	tamperedResp, err := unauthClient.Get(env.url(tampered))
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	tamperedResp.Body.Close()
	if tamperedResp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected 403 for tampered access ticket, got %d", tamperedResp.StatusCode)
	}
}

func TestAsset_StableURLOnS3IsCapability(t *testing.T) {
	env := setupAssetTestServerWithS3(t)

	user, err := env.core.CreateUser(env.ctx, "system", "s3authuser", "S3 Auth User", "password123")
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, user.Id, "channel", "", "s3testroom", "S3 Test Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, user.Id, "channel", user.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	env.login(t, "s3authuser", "password123")

	imageData := createAssetTestPNG(t, 400, 300)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "Test S3 message", imageData, "s3-auth-test.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()
	if attachmentURL == "" || thumbnailURL == "" {
		t.Fatal("Expected original and thumbnail stable asset URLs")
	}

	// Anonymous client — the access-ticket URL alone should be enough to fetch.
	unauthClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	originalResp, err := unauthClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	originalResp.Body.Close()
	if originalResp.StatusCode != http.StatusOK {
		t.Errorf("S3 image stable URL: expected 200 with access ticket, got %d", originalResp.StatusCode)
	}

	transformResp, err := unauthClient.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	transformResp.Body.Close()
	if transformResp.StatusCode != http.StatusOK {
		t.Errorf("S3 transform URL: expected 200 with access ticket, got %d", transformResp.StatusCode)
	}

	// The public server route probes only the separate instance/ namespace and
	// must never fall through to S3 attachments/ objects.
	publicOriginal, err := unauthClient.Get(env.url("/assets/server/" + attachment.GetId()))
	if err != nil {
		t.Fatalf("S3 public original probe: %v", err)
	}
	publicOriginal.Body.Close()
	if publicOriginal.StatusCode != http.StatusNotFound {
		t.Fatalf("S3 public original probe status = %d, want 404", publicOriginal.StatusCode)
	}
	publicTransformURL := env.core.GetTransformedServerAssetURL(attachment.GetId(), 64, 64, "cover")
	publicTransform, err := unauthClient.Get(env.url(publicTransformURL))
	if err != nil {
		t.Fatalf("S3 public transform probe: %v", err)
	}
	publicTransform.Body.Close()
	if publicTransform.StatusCode != http.StatusNotFound {
		t.Fatalf("S3 public transform probe status = %d, want 404", publicTransform.StatusCode)
	}
}

func TestAsset_HLSGenerationIsAuthorizedAndBackendIndependent(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(*testing.T) *assetTestEnv
	}{
		{name: "NATS", setup: setupAssetTestServer},
		{name: "S3", setup: setupAssetTestServerWithS3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := tt.setup(t)
			login := "hls-" + strings.ToLower(tt.name)
			viewer, err := env.core.CreateUser(env.ctx, core.SystemActorID, login, "HLS Viewer", "password123")
			if err != nil {
				t.Fatalf("CreateUser: %v", err)
			}
			room, err := env.core.CreateRoom(env.ctx, viewer.Id, core.KindChannel, "", login+"-room", "HLS Room")
			if err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}
			if _, err := env.core.JoinRoom(env.ctx, viewer.Id, core.KindChannel, viewer.Id, room.Id); err != nil {
				t.Fatalf("JoinRoom: %v", err)
			}

			original, err := env.core.UploadAttachment(env.ctx, viewer.Id, room.Id, "clip.mp4", "video/mp4", bytes.NewReader([]byte("source")))
			if err != nil {
				t.Fatalf("UploadAttachment: %v", err)
			}
			segment, err := env.core.UploadDerivativeAttachment(env.ctx, original.GetId(), evtv1.AssetDerivativeRole_ASSET_DERIVATIVE_ROLE_HLS_MEDIA_SEGMENT, room.Id, "segment-00000.ts", "video/mp2t", bytes.NewReader([]byte("segment-bytes")))
			if err != nil {
				t.Fatalf("UploadDerivativeAttachment(segment): %v", err)
			}
			if err := env.core.RecordAssetProcessingStarted(env.ctx, core.SystemActorID, room.Id, "E-hls", original.GetId()); err != nil {
				t.Fatalf("RecordAssetProcessingStarted: %v", err)
			}
			hls := &evtv1.AssetProcessedHLS{
				Renditions: []*evtv1.AssetHLSRendition{{
					Width: 640, Height: 360, Bandwidth: 500000,
					Segments: []*evtv1.AssetHLSSegment{{AssetId: segment.GetId(), DurationMs: 6000}},
				}},
			}
			if err := env.core.RecordAssetProcessedWithHLS(env.ctx, core.SystemActorID, room.Id, "E-hls", original.GetId(), 6000, 640, 360, nil, nil, hls); err != nil {
				t.Fatalf("RecordAssetProcessedWithHLS: %v", err)
			}

			masterURL := env.core.GetStableHLSMasterPlaylistAssetURL(original.GetId(), viewer.Id).URL
			plainClient := &http.Client{}
			masterResp, err := plainClient.Get(env.url(masterURL))
			if err != nil {
				t.Fatalf("GET master: %v", err)
			}
			masterBody, _ := io.ReadAll(masterResp.Body)
			masterResp.Body.Close()
			if masterResp.StatusCode != http.StatusOK {
				t.Fatalf("master status = %d, body = %s", masterResp.StatusCode, masterBody)
			}
			mediaURL := firstHLSURI(t, masterBody)
			if !strings.Contains(mediaURL, "/renditions/0/playlist.m3u8?access=") {
				t.Fatalf("rewritten media URL = %q", mediaURL)
			}

			mediaResp, err := plainClient.Get(env.url(mediaURL))
			if err != nil {
				t.Fatalf("GET media: %v", err)
			}
			mediaBody, _ := io.ReadAll(mediaResp.Body)
			mediaResp.Body.Close()
			if mediaResp.StatusCode != http.StatusOK {
				t.Fatalf("media status = %d, body = %s", mediaResp.StatusCode, mediaBody)
			}
			segmentURL := firstHLSURI(t, mediaBody)
			segmentResp, err := plainClient.Get(env.url(segmentURL))
			if err != nil {
				t.Fatalf("GET segment: %v", err)
			}
			segmentBody, _ := io.ReadAll(segmentResp.Body)
			segmentResp.Body.Close()
			if segmentResp.StatusCode != http.StatusOK || string(segmentBody) != "segment-bytes" {
				t.Fatalf("segment status/body = %d/%q", segmentResp.StatusCode, segmentBody)
			}

			if err := env.core.LeaveRoom(env.ctx, viewer.Id, core.KindChannel, viewer.Id, room.Id); err != nil {
				t.Fatalf("LeaveRoom: %v", err)
			}
			revoked, err := plainClient.Get(env.url(masterURL))
			if err != nil {
				t.Fatalf("GET revoked master: %v", err)
			}
			revoked.Body.Close()
			if revoked.StatusCode != http.StatusForbidden {
				t.Fatalf("revoked master status = %d, want 403", revoked.StatusCode)
			}
		})
	}
}

func TestHLSDerivativeRequiresExpectedParentAndRole(t *testing.T) {
	env := setupAssetTestServer(t)
	viewer, err := env.core.CreateUser(env.ctx, core.SystemActorID, "hls-derivative", "HLS Viewer", "password123")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, viewer.Id, core.KindChannel, "", "hls-derivative-room", "HLS Room")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	original, err := env.core.UploadAttachment(env.ctx, viewer.Id, room.Id, "clip.mp4", "video/mp4", bytes.NewReader([]byte("source")))
	if err != nil {
		t.Fatalf("UploadAttachment(original): %v", err)
	}
	otherOriginal, err := env.core.UploadAttachment(env.ctx, viewer.Id, room.Id, "other.mp4", "video/mp4", bytes.NewReader([]byte("other source")))
	if err != nil {
		t.Fatalf("UploadAttachment(other): %v", err)
	}
	wrongParent, err := env.core.UploadDerivativeAttachment(env.ctx, otherOriginal.GetId(), evtv1.AssetDerivativeRole_ASSET_DERIVATIVE_ROLE_HLS_MEDIA_SEGMENT, room.Id, "other-segment.ts", "video/mp2t", bytes.NewReader([]byte("segment")))
	if err != nil {
		t.Fatalf("UploadDerivativeAttachment(wrong parent): %v", err)
	}
	wrongRole, err := env.core.UploadDerivativeAttachment(env.ctx, original.GetId(), evtv1.AssetDerivativeRole_ASSET_DERIVATIVE_ROLE_VIDEO_VARIANT, room.Id, "variant.mp4", "video/mp4", bytes.NewReader([]byte("variant")))
	if err != nil {
		t.Fatalf("UploadDerivativeAttachment(wrong role): %v", err)
	}

	server := &HTTPServer{core: env.core}
	for _, tt := range []struct {
		name    string
		assetID string
	}{
		{name: "wrong parent", assetID: wrongParent.GetId()},
		{name: "wrong role", assetID: wrongRole.GetId()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			if _, ok := server.hlsDerivative(c, original.GetId(), tt.assetID, evtv1.AssetDerivativeRole_ASSET_DERIVATIVE_ROLE_HLS_MEDIA_SEGMENT); ok {
				t.Fatal("hlsDerivative accepted an unrelated derivative")
			}
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", recorder.Code)
			}
		})
	}
}

func firstHLSURI(t *testing.T, playlist []byte) string {
	t.Helper()
	for line := range strings.SplitSeq(string(playlist), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	t.Fatal("playlist contained no URI")
	return ""
}

func TestRenderHLSPlaylistsFromManifest(t *testing.T) {
	hls := &evtv1.AssetProcessedHLS{Renditions: []*evtv1.AssetHLSRendition{{
		Width: 640, Height: 360, Bandwidth: 500_000,
		Segments: []*evtv1.AssetHLSSegment{{AssetId: "A-one", DurationMs: 6000}, {AssetId: "A-two", DurationMs: 1500}},
	}}}
	master, err := renderHLSMasterPlaylist(hls, func(index int) string { return fmt.Sprintf("/rendition/%d", index) })
	if err != nil {
		t.Fatalf("render master: %v", err)
	}
	if got := string(master); !strings.Contains(got, "BANDWIDTH=500000,RESOLUTION=640x360\n/rendition/0") {
		t.Fatalf("master playlist = %q", got)
	}
	media, err := renderHLSMediaPlaylist(hls.GetRenditions()[0], func(index int) string { return fmt.Sprintf("/segment/%d", index) })
	if err != nil {
		t.Fatalf("render media: %v", err)
	}
	if got := string(media); !strings.Contains(got, "#EXT-X-TARGETDURATION:6") || !strings.Contains(got, "#EXTINF:1.500,\n/segment/1") || !strings.HasSuffix(got, "#EXT-X-ENDLIST\n") {
		t.Fatalf("media playlist = %q", got)
	}
}

// TestAsset_RevokedMembership_RevokesStableURL covers the "kick / leave"
// path under the per-user access-ticket model.
//
// 【本地改动 2026-10-05】原测试用 attachment.GetAssetUrl()（fork 下是公开 URL）
// 断言退群后 403。公开 URL 本就不校验成员，所以「退群吊销」在 fork 里不是它的
// 语义——这是分歧 2 明确接受的代价（见 core 的 resolvePublicAttachment 注释
// 与 FORK-DIVERGENCE.md 第 2 节）。
//
// 改成分别守护两条路由各自的契约：
//   - 公开 URL：退群后仍可访问（记录 fork 的取舍，防有人「顺手」改回去）
//   - ticket URL：退群后必须 403（上游语义仍然被守护，没有被公开 URL 稀释）
func TestAsset_RevokedMembership_RevokesStableURL(t *testing.T) {
	bypass := false
	env := setupAssetTestServerWithConfigOptions(t, true, false, &bypass)

	owner, err := env.core.CreateUser(env.ctx, "system", "asset-owner", "Owner", "password123")
	if err != nil {
		t.Fatalf("Failed to create owner: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, owner.Id, "channel", "", "private-room", "Private Room")
	if err != nil {
		t.Fatalf("Failed to create room: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, owner.Id, "channel", owner.Id, room.Id); err != nil {
		t.Fatalf("Failed to join room: %v", err)
	}

	env.login(t, "asset-owner", "password123")
	imageData := createAssetTestPNG(t, 400, 300)
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "private", imageData, "private.png")
	attachmentURL := attachment.GetAssetUrl().GetUrl()
	thumbnailURL := attachment.GetThumbnailAssetUrl().GetUrl()

	// Sanity check: owner can fetch their own URL without a cookie because the
	// access ticket is the capability.
	plainClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	r, err := plainClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("pre-leave GET: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected stable URL to work pre-leave, got %d", r.StatusCode)
	}
	thumb, err := plainClient.Get(env.url(thumbnailURL))
	if err != nil {
		t.Fatalf("pre-leave thumbnail GET: %v", err)
	}
	thumb.Body.Close()
	if thumb.StatusCode != http.StatusOK {
		t.Fatalf("expected stable thumbnail to work pre-leave, got %d", thumb.StatusCode)
	}

	// Owner leaves the room, so their stable access-ticket URL should stop working.
	if err := env.core.LeaveRoom(env.ctx, owner.Id, "channel", owner.Id, room.Id); err != nil {
		t.Fatalf("LeaveRoom: %v", err)
	}

	// 公开 URL：退群不吊销（fork 明确接受的取舍）。
	r2, err := plainClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("post-leave GET: %v", err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Errorf("fork public URL should survive room leave, got %d", r2.StatusCode)
	}

	// ticket URL：退群必须吊销（上游契约在 fork 的 ticket 路由上仍然有效）。
	ticketURL := env.core.GetStableAttachmentAssetURL(attachment.GetId(), owner.Id).URL
	if ticketURL == "" {
		t.Fatal("Expected a signed attachment URL")
	}
	ticketResp, err := plainClient.Get(env.url(ticketURL))
	if err != nil {
		t.Fatalf("post-leave ticket GET: %v", err)
	}
	ticketResp.Body.Close()
	if ticketResp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403 after ticket user left the room, got %d", ticketResp.StatusCode)
	}
	ticketThumb := legacyTransformURL(t, attachment.GetId(), owner.Id, ticketURL)
	thumb2, err := plainClient.Get(env.url(ticketThumb))
	if err != nil {
		t.Fatalf("post-leave thumbnail GET: %v", err)
	}
	thumb2.Body.Close()
	if thumb2.StatusCode != http.StatusForbidden {
		t.Errorf("expected cached thumbnail ticket to fail after leave, got %d", thumb2.StatusCode)
	}
}

func TestAsset_RevokedMessageReadRevokesStableURL(t *testing.T) {
	env := setupAssetTestServerWithS3(t)

	viewer, err := env.core.CreateUser(env.ctx, core.SystemActorID, "asset-read-viewer", "Asset Read Viewer", "password123")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, viewer.Id, core.KindChannel, "", "asset-read-room", "")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := env.core.JoinRoom(env.ctx, viewer.Id, core.KindChannel, viewer.Id, room.Id); err != nil {
		t.Fatalf("JoinRoom: %v", err)
	}
	env.login(t, "asset-read-viewer", "password123")
	_, attachment := env.postAssetMessageWithAttachment(t, room.Id, "private", createAssetTestPNG(t, 64, 64), "private.png")
	// 【本地改动 2026-10-05】原代码用 attachment.GetAssetUrl()（fork 下是公开
	// URL，无凭据即可访问），断言撤销 message.read 后 403 必然失败——公开 URL
	// 本就不做 RBAC。改为显式构造 ticket URL，让本测试继续守护上游的
	//「撤销权限 → ticket 失效」契约。
	attachmentURL := env.core.GetStableAttachmentAssetURL(attachment.GetId(), viewer.GetId()).URL
	if attachmentURL == "" {
		t.Fatal("Expected a signed attachment URL")
	}
	plainClient := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}

	before, err := plainClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("GET before denial: %v", err)
	}
	before.Body.Close()
	if before.StatusCode != http.StatusOK {
		t.Fatalf("status before denial = %d, want 200", before.StatusCode)
	}
	if err := env.core.DenyRoomPermission(env.ctx, core.SystemActorID, room.Id, core.RoleEveryone, core.PermMessageRead); err != nil {
		t.Fatalf("DenyRoomPermission: %v", err)
	}
	if err := env.core.DenyRoomPermission(env.ctx, core.SystemActorID, room.Id, core.RoleEveryone, core.PermMessageReadInteractions); err != nil {
		t.Fatalf("DenyRoomPermission message.read-interactions: %v", err)
	}
	after, err := plainClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("GET after denial: %v", err)
	}
	after.Body.Close()
	if after.StatusCode != http.StatusForbidden {
		t.Fatalf("status after denial = %d, want 403", after.StatusCode)
	}
}

func TestAsset_InteractionReaderCanFetchStableURL(t *testing.T) {
	env := setupAssetTestServerWithS3(t)

	author, err := env.core.CreateUser(env.ctx, core.SystemActorID, "asset-interaction-author", "Asset Interaction Author", "password123")
	if err != nil {
		t.Fatalf("CreateUser author: %v", err)
	}
	reader, err := env.core.CreateUser(env.ctx, core.SystemActorID, "asset-interaction-reader", "Asset Interaction Reader", "password123")
	if err != nil {
		t.Fatalf("CreateUser reader: %v", err)
	}
	room, err := env.core.CreateRoom(env.ctx, author.GetId(), core.KindChannel, "", "asset-interaction-room", "")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	for _, userID := range []string{author.GetId(), reader.GetId()} {
		if _, err := env.core.JoinRoom(env.ctx, userID, core.KindChannel, userID, room.GetId()); err != nil {
			t.Fatalf("JoinRoom %s: %v", userID, err)
		}
	}
	if err := env.core.DenyRoomPermission(env.ctx, core.SystemActorID, room.GetId(), core.RoleEveryone, core.PermMessageRead); err != nil {
		t.Fatalf("DenyRoomPermission message.read: %v", err)
	}
	if err := env.core.GrantUserRoomPermission(env.ctx, core.SystemActorID, room.GetId(), reader.GetId(), core.PermMessageReadInteractions); err != nil {
		t.Fatalf("GrantUserRoomPermission message.read-interactions: %v", err)
	}

	env.login(t, "asset-interaction-author", "password123")
	messageID, _ := env.postAssetMessageWithAttachment(
		t, room.GetId(), "@asset-interaction-reader related attachment", createAssetTestPNG(t, 64, 64), "related.png",
	)

	env.login(t, "asset-interaction-reader", "password123")
	messages := apiv1connect.NewMessageServiceClient(env.client, env.server.URL+connectAPIPrefix)
	message, err := messages.GetMessage(env.ctx, connect.NewRequest(&apiv1.GetMessageRequest{
		RoomId: room.GetId(), EventId: messageID,
	}))
	if err != nil {
		t.Fatalf("GetMessage as interaction reader: %v", err)
	}
	attachments := message.Msg.GetMessage().GetAttachments()
	if len(attachments) != 1 {
		t.Fatalf("interaction-scoped message attachments = %d, want 1", len(attachments))
	}
	attachmentURL := attachments[0].GetAssetUrl().GetUrl()
	if attachmentURL == "" {
		t.Fatal("interaction-scoped attachment URL is empty")
	}
	plainClient := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := plainClient.Get(env.url(attachmentURL))
	if err != nil {
		t.Fatalf("GET interaction-scoped attachment: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("interaction-scoped attachment status = %d, want 200", response.StatusCode)
	}
}

func TestAsset_RemoteImageRejectsUndecodableSources(t *testing.T) {
	env := setupAssetTestServer(t)
	valid := createAssetTestPNG(t, 64, 64)
	bodies := map[string][]byte{
		"/image.svg":     []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`),
		"/corrupt.png":   append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("x"), 64)...),
		"/truncated.png": valid[:64],
	}
	var mu sync.Mutex
	requests := map[string]int{}
	// test_endpoints lets the SSRF-safe client reach this loopback server.
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(bodies[r.URL.Path])
	}))
	t.Cleanup(source.Close)

	for path := range bodies {
		imagePath := env.core.RemoteImagePath(remoteimage.PresetAvatar, source.URL+path)
		for attempt := range 2 {
			resp, err := http.Get(env.url(imagePath))
			if err != nil {
				t.Fatalf("%s attempt %d: GET: %v", path, attempt, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s attempt %d: status = %d, want 404", path, attempt, resp.StatusCode)
			}
			if got := resp.Header.Get("Cache-Control"); got != "public, max-age=300" {
				t.Errorf("%s attempt %d: Cache-Control = %q", path, attempt, got)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	// Sources whose bytes are not a decodable image are marked as failed,
	// so the second request does not fetch them again.
	for _, path := range []string{"/image.svg", "/corrupt.png"} {
		if requests[path] != 1 {
			t.Errorf("%s: remote requests = %d, want 1", path, requests[path])
		}
	}
}

func TestAsset_RemoteImage(t *testing.T) {
	env := setupAssetTestServer(t)
	var pngData atomic.Pointer[[]byte]
	initial := createAssetTestPNG(t, 800, 400)
	pngData.Store(&initial)
	var requests atomic.Int32
	var failing atomic.Bool
	// test_endpoints lets the SSRF-safe client reach this loopback server.
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/logo.png" || failing.Load() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(*pngData.Load())
	}))
	t.Cleanup(source.Close)
	sourceURL := source.URL + "/logo.png"

	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, err := http.Get(env.url(path))
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return resp, body
	}

	avatarPath := env.core.RemoteImagePath(remoteimage.PresetAvatar, sourceURL)
	resp, body := get(avatarPath)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode avatar: %v", err)
	}
	if cfg.Width != 256 || cfg.Height != 128 {
		t.Fatalf("avatar size = %dx%d, want 256x128", cfg.Width, cfg.Height)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=86400" {
		t.Fatalf("Cache-Control = %q", got)
	}
	avatarETag := resp.Header.Get("ETag")
	if avatarETag == "" {
		t.Fatal("missing ETag")
	}

	// The pipeline stores derivatives in the background. Once it has, the
	// transform cache answers without a remote fetch.
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, _ := get(avatarPath)
		if resp.Header.Get("X-Cache") == "HIT" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("avatar was not cached")
		}
		time.Sleep(20 * time.Millisecond)
	}
	fetches := requests.Load()
	if resp, _ := get(avatarPath); resp.Header.Get("X-Cache") != "HIT" || requests.Load() != fetches {
		t.Fatalf("cached read: X-Cache=%q, remote fetches %d -> %d", resp.Header.Get("X-Cache"), fetches, requests.Load())
	}

	// Another preset needs its own signed URL.
	bannerPath := env.core.RemoteImagePath(remoteimage.PresetBanner, sourceURL)
	resp, body = get(bannerPath)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("banner status = %d, want 200", resp.StatusCode)
	}
	if cfg, _, err = image.DecodeConfig(bytes.NewReader(body)); err != nil || cfg.Width != 800 || cfg.Height != 400 {
		t.Fatalf("banner size = %dx%d (%v), want the 800x400 source", cfg.Width, cfg.Height, err)
	}

	missingPath := env.core.RemoteImagePath(remoteimage.PresetAvatar, source.URL+"/missing.png")
	signature := remoteimage.Sign("wrong-secret", remoteimage.PresetAvatar, sourceURL)
	for name, rejected := range map[string]string{
		"missing source":  missingPath,
		"wrong signature": remoteimage.RoutePrefix + "avatar/" + signature + "?url=" + url.QueryEscape(sourceURL),
		"other preset":    strings.Replace(avatarPath, "/avatar/", "/banner/", 1),
		"unknown preset":  strings.Replace(avatarPath, "/avatar/", "/original/", 1),
		"other URL":       strings.Replace(avatarPath, "logo.png", "other.png", 1),
		"missing URL":     avatarPath[:strings.Index(avatarPath, "?")],
	} {
		if resp, _ := get(rejected); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, resp.StatusCode)
		}
	}
	if resp, _ := get(missingPath); resp.Header.Get("Cache-Control") != "public, max-age=300" {
		t.Errorf("failure Cache-Control = %q, want public, max-age=300", resp.Header.Get("Cache-Control"))
	}

	// A conditional request with the current ETag gets 304.
	conditional, err := http.NewRequest(http.MethodGet, env.url(avatarPath), nil)
	if err != nil {
		t.Fatal(err)
	}
	conditional.Header.Set("If-None-Match", avatarETag)
	notModified, err := http.DefaultClient.Do(conditional)
	if err != nil {
		t.Fatalf("conditional GET: %v", err)
	}
	notModified.Body.Close()
	if notModified.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", notModified.StatusCode)
	}

	// In the next cache generation, the server fetches the source again. A
	// changed image gets another ETag, so a browser that revalidates sees the
	// change.
	now := time.Now()
	t.Cleanup(func() { remoteImageNow = time.Now })
	remoteImageNow = func() time.Time { return now.Add(remoteImageGenerationLength) }
	changed := createAssetTestPNG(t, 400, 400)
	pngData.Store(&changed)
	resp, body = get(avatarPath)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("refresh: status %d, X-Cache %q; want 200 MISS", resp.StatusCode, resp.Header.Get("X-Cache"))
	}
	if cfg, _, err = image.DecodeConfig(bytes.NewReader(body)); err != nil || cfg.Width != 256 || cfg.Height != 256 {
		t.Fatalf("refreshed avatar size = %dx%d (%v), want 256x256", cfg.Width, cfg.Height, err)
	}
	if resp.Header.Get("ETag") == avatarETag {
		t.Fatal("changed image kept its ETag")
	}

	// When the source fails in a later generation, the server serves the
	// copy of the previous generation. Wait until that copy is stored.
	sourceID := remoteimage.SourceID(sourceURL)
	refreshed := fmt.Sprintf("%s-%d", sourceID, remoteImageGeneration(sourceID, remoteImageNow()))
	cacheKey := core.ImageCacheKey(remoteImageCachePrefix, refreshed, 256, 256, "contain")
	deadline = time.Now().Add(5 * time.Second)
	for {
		if cached, err := env.core.GetCachedResize(env.ctx, cacheKey); err == nil && bytes.Equal(cached, body) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refreshed avatar was not cached")
		}
		time.Sleep(20 * time.Millisecond)
	}
	remoteImageNow = func() time.Time { return now.Add(2 * remoteImageGenerationLength) }
	failing.Store(true)
	resp, staleBody := get(avatarPath)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Cache") != "STALE" || !bytes.Equal(staleBody, body) {
		t.Fatalf("failed source: status %d, X-Cache %q; want 200 STALE with the previous copy", resp.StatusCode, resp.Header.Get("X-Cache"))
	}
}

func TestAsset_ServerVideoAnswersRangeRequests(t *testing.T) {
	env := setupAssetTestServer(t)
	videoKey := core.PublicServerAssetObjectKey(core.NewAssetID())
	video := []byte("0123456789-link-preview-mp4")
	if _, err := env.core.ServerStore().Put(env.ctx, jetstream.ObjectMeta{
		Name:    videoKey,
		Headers: map[string][]string{"Content-Type": {"video/mp4"}},
	}, bytes.NewReader(video)); err != nil {
		t.Fatalf("store video fixture: %v", err)
	}

	req, err := http.NewRequest(http.MethodGet, env.url("/assets/server/"+videoKey), nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	req.Header.Set("Range", "bytes=2-5")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("get video range: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read video range: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent || string(body) != "2345" {
		t.Fatalf("range response = %d %q, want 206 \"2345\"", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", got)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable", got)
	}

	// Without a Range header, the video streams completely.
	full, err := env.client.Get(env.url("/assets/server/" + videoKey))
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	defer full.Body.Close()
	body, err = io.ReadAll(full.Body)
	if err != nil {
		t.Fatalf("read video: %v", err)
	}
	if full.StatusCode != http.StatusOK || string(body) != string(video) {
		t.Fatalf("full response = %d %q, want 200 with the video", full.StatusCode, body)
	}
}

func TestAsset_ServerVideoRangeWaitsForFreeBuffer(t *testing.T) {
	env := setupAssetTestServer(t)
	videoKey := core.PublicServerAssetObjectKey(core.NewAssetID())
	if _, err := env.core.ServerStore().Put(env.ctx, jetstream.ObjectMeta{
		Name:    videoKey,
		Headers: map[string][]string{"Content-Type": {"video/mp4"}},
	}, bytes.NewReader([]byte("0123456789"))); err != nil {
		t.Fatalf("store video fixture: %v", err)
	}
	// Hold every buffer slot, as concurrent slow readers would.
	for range cap(bufferedServerVideoSlots) {
		bufferedServerVideoSlots <- struct{}{}
	}
	released := false
	release := func() {
		if !released {
			released = true
			for range cap(bufferedServerVideoSlots) {
				<-bufferedServerVideoSlots
			}
		}
	}
	t.Cleanup(release)

	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, env.url("/assets/server/"+videoKey), nil)
		if err != nil {
			done <- result{err: err}
			return
		}
		req.Header.Set("Range", "bytes=0-3")
		resp, err := env.client.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: string(body), err: err}
	}()

	select {
	case r := <-done:
		t.Fatalf("request finished while all buffers were busy: %d %q %v", r.status, r.body, r.err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	r := <-done
	if r.err != nil {
		t.Fatalf("get video range: %v", r.err)
	}
	if r.status != http.StatusPartialContent || r.body != "0123" {
		t.Fatalf("range response = %d %q, want 206 \"0123\"", r.status, r.body)
	}
}

func TestAsset_ServerVideoStreamsCompletelyAfterBoundedWait(t *testing.T) {
	env := setupAssetTestServer(t)
	videoKey := core.PublicServerAssetObjectKey(core.NewAssetID())
	if _, err := env.core.ServerStore().Put(env.ctx, jetstream.ObjectMeta{
		Name:    videoKey,
		Headers: map[string][]string{"Content-Type": {"video/mp4"}},
	}, bytes.NewReader([]byte("0123456789"))); err != nil {
		t.Fatalf("store video fixture: %v", err)
	}
	wait := bufferedServerVideoSlotWait
	bufferedServerVideoSlotWait = 50 * time.Millisecond
	// Stalled clients hold every buffer slot.
	for range cap(bufferedServerVideoSlots) {
		bufferedServerVideoSlots <- struct{}{}
	}
	t.Cleanup(func() {
		for range cap(bufferedServerVideoSlots) {
			<-bufferedServerVideoSlots
		}
		bufferedServerVideoSlotWait = wait
	})

	req, err := http.NewRequest(http.MethodGet, env.url("/assets/server/"+videoKey), nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	req.Header.Set("Range", "bytes=0-3")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read video: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "0123456789" {
		t.Fatalf("response = %d %q, want the complete video with 200", resp.StatusCode, body)
	}
}
