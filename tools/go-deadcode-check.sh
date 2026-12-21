#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 ChattoCorp GmbH
# SPDX-License-Identifier: AGPL-3.0-or-later

# Reports Go functions in the module in the current directory that no
# program of the module can reach. Run it from cli/.
#
# deadcode runs twice: for the default build and for the combined build tags
# "bootstrap,test_endpoints,integration". A function is dead only when
# neither build reaches it, so the script reports the intersection of both
# results. It ignores internal/testutil/, which holds test helpers, and pkg/,
# which holds public packages of the module.
#
# deadcode does not count calls from tests. To resolve a finding, delete the
# function and the tests that only test it. If tests use the function to set
# up or inspect other behavior, change them to use the production code, or
# move the function into a _test.go file of the same package.

set -euo pipefail

# Exact findings to accept, one per line. Give the reason in a comment.
allowed=(
	# The accessor of the NATS resource registry. Tests of other packages,
	# such as TestStorageConfigsArePinned and testutil.ResetChattoJetStream,
	# need it.
	"internal/natsresources/natsresources.go: unreachable func: Current"

	# 【本地改动 2026-12-13 合并上游】以下 17 项是 fork 自己停用的
	# "上传期重编码" 管线,在 fork main 上就已经没有生产调用者了(fork 的
	# CI 那时还没有 lint-cli 这个 job,所以一直没暴露)。它们不是这次合并
	# 造成的,也不影响运行时行为:
	#
	# 2026-09-02 ~ 2026-09-12 之间,room 附件上传会把图片重编码成原尺寸
	# AVIF(attachment_image.go 的 PrepareAttachmentImage),服务端资产上传
	# 也走过通用 WebP 编码器(webp.go 的 EncodeWebP)。2026-09-12 起附件
	# 上传改回 "原图原样存、尺寸只读文件头"(见 core/attachments.go 的
	# storeSeekableAttachmentBinary),服务端资产改走
	# processServerAssetImage(ffmpeg TransformImageWithFFmpeg +
	# nativewebp.Encode),这条通用编码链路就没有调用者了。
	#
	# 保留而不是删除的原因:ProcessAttachmentImage 等仍是导出 API,
	# attachment_image.go / avif.go / webp.go 里的注释记录了 2026-09 这段
	# 决策历史,删掉就等于把 "为什么附件不重编码" 的来龙去脉一起删了。
	# 要清理的话应当单独提一次 commit(连同它们的 _test.go),不要混在
	# 上游合并里。
	"internal/assets/attachment_image.go: unreachable func: PrepareAttachmentImage"
	"internal/assets/attachment_image.go: unreachable func: goImageDimensions"
	"internal/assets/avif.go: unreachable func: AVIFAvailable"
	"internal/assets/avif.go: unreachable func: EncodeAVIF"
	"internal/assets/avif.go: unreachable func: markAVIFUnavailable"
	"internal/assets/avif.go: unreachable func: selectAVIFEncoder"
	"internal/assets/avif.go: unreachable func: writeTempImageInput"
	"internal/assets/images.go: unreachable func: ProcessAttachmentImage"
	"internal/assets/images.go: unreachable func: ProcessAttachmentImageWithConfig"
	"internal/assets/images.go: unreachable func: ProcessAvatarImage"
	"internal/assets/images.go: unreachable func: ProcessBannerImage"
	"internal/assets/images.go: unreachable func: ProcessBannerImageWithConfig"
	"internal/assets/images.go: unreachable func: ProcessLogoImage"
	"internal/assets/webp.go: unreachable func: EncodeWebP"
	"internal/assets/webp.go: unreachable func: WebPAvailable"
	"internal/assets/webp.go: unreachable func: hasWebPEncoder"
)

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

# run_deadcode writes the sorted findings of one build to a file. It removes
# line and column numbers so that the results of both builds can be compared.
run_deadcode() {
	local out="$1"
	shift
	deadcode "$@" ./... >"$workdir/raw"
	sed -E 's/:[0-9]+:[0-9]+: /: /' "$workdir/raw" | sort -u >"$out"
}

run_deadcode "$workdir/default"
run_deadcode "$workdir/tagged" -tags bootstrap,test_endpoints,integration

comm -12 "$workdir/default" "$workdir/tagged" |
	grep -v -e '^internal/testutil/' -e '^pkg/' >"$workdir/dead" || true
printf '%s\n' "${allowed[@]}" | sort -u >"$workdir/allowed"

found=0
findings="$(comm -23 "$workdir/dead" "$workdir/allowed")"
if [ -n "$findings" ]; then
	printf '%s\n' "$findings" >&2
	printf 'Delete unreachable code, or move a test-only helper into a _test.go file.\n' >&2
	found=1
fi
stale="$(comm -13 "$workdir/dead" "$workdir/allowed")"
if [ -n "$stale" ]; then
	printf 'Remove these entries from the allowed list in %s:\n%s\n' "$0" "$stale" >&2
	found=1
fi

exit "$found"
