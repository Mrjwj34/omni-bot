package bilibili

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"omni-bot/internal/protocol"
)

type stubBlobUploader struct {
	uploads [][]byte
	mimes   []string
}

func (s *stubBlobUploader) Upload(_ context.Context, mimeType string, data []byte) (protocol.MediaRef, error) {
	s.uploads = append(s.uploads, append([]byte(nil), data...))
	s.mimes = append(s.mimes, mimeType)
	return protocol.MediaRef{
		BlobID:    "blob-bili-mp4-1",
		MIMEType:  mimeType,
		SizeBytes: int64(len(data)),
	}, nil
}

func TestResolver_EnrichesMetadataCommentsAndVideo(t *testing.T) {
	t.Parallel()

	fakeMP4 := []byte("\x00\x00\x00\x18ftypmp42bili-full-video-bytes")
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]string{"b_3": "buvid3-test", "b_4": "buvid4-test"},
			})
		case "/x/web-interface/view":
			if got := r.URL.Query().Get("bvid"); got != "BV1X1y3zjEcW" {
				http.Error(w, "unexpected bvid: "+got, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     "BV1X1y3zjEcW",
					"aid":      123456,
					"cid":      654321,
					"title":    "达里奥只有一个蛋",
					"desc":     "大肥鱼激情演唱现场",
					"tname":    "鬼畜",
					"duration": 185,
					"owner":    map[string]any{"name": "测试UP主"},
					"stat":     map[string]any{"view": 570000, "danmaku": 430, "like": 29000},
				},
			})
		case "/x/v2/reply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"replies": []map[string]any{
						{
							"like":    330,
							"member":  map[string]any{"uname": "路人甲"},
							"content": map[string]any{"message": "绷不住了太魔性"},
						},
					},
				},
			})
		case "/x/player/playurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"durl": []map[string]any{
						{
							"url":  srvURL + "/stream.mp4",
							"size": len(fakeMP4),
						},
					},
				},
			})
		case "/stream.mp4":
			if !strings.Contains(r.Header.Get("Referer"), "BV1X1y3zjEcW") {
				http.Error(w, "missing bilibili referer", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(fakeMP4)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	resolver := NewResolver(Options{APIBase: srv.URL})
	blobs := &stubBlobUploader{}

	res, ok := resolver.Resolve(t.Context(), "https://www.bilibili.com/video/BV1X1y3zjEcW?share_source=qq", blobs)
	if !ok {
		t.Fatal("expected Resolve to succeed")
	}
	if res.BVID != "BV1X1y3zjEcW" || res.CanonicalURL != "https://www.bilibili.com/video/BV1X1y3zjEcW" {
		t.Fatalf("unexpected resolved identity: %+v", res)
	}
	for _, want := range []string{"[B站视频分享 | 已载入原片", "《达里奥只有一个蛋》", "UP主:测试UP主", "时长:03:05", "播放:57.0万", "高赞热评: 1.@路人甲(👍330):“绷不住了太魔性”"} {
		if !strings.Contains(res.CardText, want) {
			t.Fatalf("CardText missing %q:\n%s", want, res.CardText)
		}
	}
	if res.Video == nil || res.Video.BlobID != "blob-bili-mp4-1" {
		t.Fatalf("expected uploaded video blob ref, got %+v", res.Video)
	}
	if len(blobs.uploads) != 1 || !bytes.Equal(blobs.uploads[0], fakeMP4) {
		t.Fatalf("unexpected uploaded video payload count=%d", len(blobs.uploads))
	}

	// Second call hits cache without re-uploading.
	res2, ok := resolver.Resolve(t.Context(), "https://www.bilibili.com/video/BV1X1y3zjEcW", blobs)
	if !ok || res2.CardText != res.CardText || len(blobs.uploads) != 1 {
		t.Fatalf("expected cached resolution without duplicate upload: ok=%v uploads=%d", ok, len(blobs.uploads))
	}
}

func TestResolver_ResolveShortLinkDoesNotFollowRedirect(t *testing.T) {
	t.Parallel()

	var targetHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/short":
			w.Header().Set("Location", "https://www.bilibili.com/video/BV1yr1Tz4EuM?p=2")
			w.WriteHeader(http.StatusFound)
		default:
			targetHits.Add(1)
			http.Error(w, "anti-bot 412", http.StatusPreconditionFailed)
		}
	}))
	defer srv.Close()

	resolver := NewResolver(Options{APIBase: srv.URL})
	got := resolver.resolveShortLink(t.Context(), srv.URL+"/short")
	if got != "https://www.bilibili.com/video/BV1yr1Tz4EuM?p=2" {
		t.Fatalf("expected Location URL directly, got %q", got)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("expected no redirect follow, got %d hits", targetHits.Load())
	}
}
