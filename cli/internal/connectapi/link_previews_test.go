package connectapi

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/chattocorp/chatto/cli/internal/core"

	evtv1 "github.com/chattocorp/chatto/cli/internal/pb/chatto/core/evt/v1"
)

func TestAPILinkPreviewMapsProviderNeutralSocialPost(t *testing.T) {
	publishedAt := timestamppb.New(time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC))
	preview := apiLinkPreview(context.Background(), &API{}, &evtv1.LinkPreview{
		Url:         "https://bsky.app/profile/bsky.app/post/example",
		Title:       "Bluesky (@bsky.app)",
		Description: "A post rendered by Chatto.",
		EmbedType:   "bluesky",
		SocialPost: &evtv1.SocialPostPreview{
			Provider: "bluesky",
			Url:      "https://bsky.app/profile/bsky.app/post/example",
			Author: &evtv1.SocialPostAuthor{
				DisplayName: "Bluesky",
				Handle:      "bsky.app",
			},
			Text:        "A post rendered by Chatto.",
			PublishedAt: publishedAt,
			ExternalLink: &evtv1.SocialPostExternalLink{
				Url:         "https://example.com/story",
				Title:       "Story",
				Description: "Description",
			},
			ContentWarning: new("Spoilers"),
			QuotedPost: &evtv1.SocialPostPreview{
				Provider: "bluesky",
				Url:      "https://bsky.app/profile/quoted.example/post/quoted",
				Author:   &evtv1.SocialPostAuthor{Handle: "quoted.example"},
				Text:     "Quoted words.",
			},
		},
	})

	require.NotNil(t, preview.GetSocialPost())
	assert.Equal(t, "bluesky", preview.GetSocialPost().GetProvider())
	assert.Equal(t, "A post rendered by Chatto.", preview.GetSocialPost().GetText())
	assert.Equal(t, "Bluesky", preview.GetSocialPost().GetAuthor().GetDisplayName())
	assert.Equal(t, "bsky.app", preview.GetSocialPost().GetAuthor().GetHandle())
	assert.Equal(t, publishedAt, preview.GetSocialPost().GetPublishedAt())
	assert.Equal(t, "https://example.com/story", preview.GetSocialPost().GetExternalLink().GetUrl())
	assert.Equal(t, "Spoilers", preview.GetSocialPost().GetContentWarning())
	assert.Equal(t, "https://bsky.app/profile/bsky.app/post/example", preview.GetSocialPost().GetUrl())
	require.NotNil(t, preview.GetSocialPost().GetQuotedPost())
	assert.Equal(t, "Quoted words.", preview.GetSocialPost().GetQuotedPost().GetText())
	assert.Equal(t, "https://bsky.app/profile/quoted.example/post/quoted", preview.GetSocialPost().GetQuotedPost().GetUrl())
}

// 【本地改动 2026-10-05】恢复上游的 TestAPILinkPreviewImageURLsUseRequestOrigin。
// 上游合并本 fork 的 link_previews.go 时，把 absolutizeMediaURL 包装连同 ctx 参数
// 一起丢掉了：core 的 GetTransformedServerAssetURLWithFilename 只返回相对路径，
// 于是预览图/社交帖头像/引文图全部退化成相对路径。这个测试正是守护该行为的，
// 随签名改动一起被误删——恢复它正是为了不再靠「合并时小心点」来维持正确性。
// fork 的分歧只有尾段形态（{fn.ext}），origin 语义仍与上游一致，故断言原样保留。
func TestAPILinkPreviewImageURLsUseRequestOrigin(t *testing.T) {
	env := newConnectAPITestEnv(t)
	image := &evtv1.AssetRecord{Id: "Apreviewimage01", Storage: &evtv1.AssetRecord_Nats{Nats: &evtv1.NATSAsset{Key: "Apreviewimage01"}}}
	preview := &evtv1.LinkPreview{
		Url:        "https://example.com/story",
		ImageAsset: image,
		SocialPost: &evtv1.SocialPostPreview{
			Author: &evtv1.SocialPostAuthor{Handle: "author.example", AvatarAsset: image},
		},
	}
	ctx := WithRequestBaseURL(context.Background(), "https://alias.example")

	env.api.config.Webserver.URL = "https://chat.example"
	mapped := apiLinkPreview(ctx, env.api, preview)
	assert.True(t, strings.HasPrefix(mapped.GetImageUrl(), "https://alias.example/assets/server/"), "image URL = %q", mapped.GetImageUrl())
	avatarURL := mapped.GetSocialPost().GetAuthor().GetAvatarUrl()
	assert.True(t, strings.HasPrefix(avatarURL, "https://alias.example/assets/server/"), "author avatar URL = %q", avatarURL)

	// Without webserver.url, the direct request origin can have the wrong
	// scheme behind a TLS-terminating proxy, so the paths stay relative.
	env.api.config.Webserver.URL = ""
	mapped = apiLinkPreview(ctx, env.api, preview)
	assert.True(t, strings.HasPrefix(mapped.GetImageUrl(), "/assets/server/"), "image URL = %q", mapped.GetImageUrl())
	avatarURL = mapped.GetSocialPost().GetAuthor().GetAvatarUrl()
	assert.True(t, strings.HasPrefix(avatarURL, "/assets/server/"), "author avatar URL = %q", avatarURL)
}

func TestAPILinkPreviewMapsMediaToUntransformedURLs(t *testing.T) {
	env := newConnectAPITestEnv(t)
	env.api.config.Webserver.URL = "https://chat.example"
	ctx := WithRequestBaseURL(context.Background(), "https://chat.example")
	still := &evtv1.AssetRecord{Id: "Astillimage0001", Storage: &evtv1.AssetRecord_Nats{Nats: &evtv1.NATSAsset{Key: "public/Astillimage0001"}}}
	original := &evtv1.AssetRecord{Id: "Aoriginalgif01", ContentType: "image/gif", Storage: &evtv1.AssetRecord_Nats{Nats: &evtv1.NATSAsset{Key: "public/Aoriginalgif01"}}}
	video := &evtv1.AssetRecord{Id: "Aconvertedmp41", Storage: &evtv1.AssetRecord_Nats{Nats: &evtv1.NATSAsset{Key: "public/Aconvertedmp41"}}}
	preview := &evtv1.LinkPreview{
		Url:        "https://example.com/cat.gif",
		EmbedType:  "media",
		ImageAsset: still,
		Media:      &evtv1.MediaPreview{Original: original, Width: 320, Height: 240, Animated: true},
	}

	mapped := apiLinkPreview(ctx, env.api, preview)
	require.NotNil(t, mapped.GetMedia())
	assert.Equal(t, "https://chat.example/assets/server/public/Aoriginalgif01", mapped.GetMedia().GetUrl())
	assert.Equal(t, uint32(320), mapped.GetMedia().GetWidth())
	assert.Equal(t, uint32(240), mapped.GetMedia().GetHeight())
	assert.True(t, mapped.GetMedia().GetAnimated())
	assert.Equal(t, "image/gif", mapped.GetMedia().GetContentType())
	assert.Nil(t, mapped.GetMedia().VideoUrl)
	// Older clients show the still image in a normal card.
	// 【本地改动 2026-12-13 合并上游】上游断言 `/assets/server/public/{id}/t/`（带
	// transform 段）。fork 的 GetTransformedServerAssetURLWithFilename 刻意忽略
	// width/height/fit（见 core/attachments.go 的【本地改动 2026-09-13】注释：
	// 服务端资产上传期已缩放压成有损 WebP，请求期拼 /t/{w}x{h}/{fit} 只会请求一份
	// 等价资源），尾段是 {fn.ext}。这条断言在 fork main 上就与实现不符，靠 Go 测试
	// 缓存蒙混过关；合并后缓存失效暴露出来。
	assert.Contains(t, mapped.GetImageUrl(), "/assets/server/public/Astillimage0001")
	assert.NotContains(t, mapped.GetImageUrl(), "/t/")

	preview.Media.Video = video
	mapped = apiLinkPreview(ctx, env.api, preview)
	assert.Equal(t, "https://chat.example/assets/server/public/Aconvertedmp41", mapped.GetMedia().GetVideoUrl())

	preview.Media = nil
	assert.Nil(t, apiLinkPreview(ctx, env.api, preview).GetMedia())
}

// A message can be sent before its GIF is converted. Readers still get the
// MP4 once it is stored.
func TestAPILinkPreviewResolvesLaterMP4(t *testing.T) {
	env := newConnectAPITestEnv(t)
	ctx := t.Context()
	sourceID := core.NewAssetID()
	sourceKey := core.PublicServerAssetObjectKey(sourceID)
	_, err := env.api.core.ServerStore().Put(ctx, jetstream.ObjectMeta{
		Name:    sourceKey,
		Headers: map[string][]string{"Content-Type": {"image/gif"}},
	}, bytes.NewReader([]byte("GIF89a")))
	require.NoError(t, err)
	preview := &evtv1.LinkPreview{
		Url:       "https://example.com/cat.gif",
		EmbedType: "media",
		Media: &evtv1.MediaPreview{
			Original: &evtv1.AssetRecord{Id: sourceID, ContentType: "image/gif", Storage: &evtv1.AssetRecord_Nats{Nats: &evtv1.NATSAsset{Key: sourceKey}}},
			Animated: true,
		},
	}
	assert.Nil(t, apiLinkPreview(ctx, env.api, preview).GetMedia().VideoUrl)

	require.NoError(t, env.api.core.ProcessLinkPreviewMediaJob(ctx, sourceID, func(context.Context, string, io.Reader) ([]byte, error) {
		return []byte("mp4"), nil
	}))
	videoURL := apiLinkPreview(ctx, env.api, preview).GetMedia().GetVideoUrl()
	assert.Contains(t, videoURL, "/assets/server/public/A")
	assert.Nil(t, preview.GetMedia().GetVideo(), "mapping does not change the stored message")
}
