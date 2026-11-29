package bilibili

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"omni-bot/internal/protocol"
)

const (
	defaultAPIBase       = "https://api.bilibili.com"
	defaultMaxVideoBytes = 128 << 20
	biliUserAgent        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	biliCookieTTL        = 6 * time.Hour
	biliResultCacheTTL   = 6 * time.Hour
	biliMaxCacheItems    = 128
	videoDownloadTimeout = 120 * time.Second
)

var (
	b23ShortURLPattern = regexp.MustCompile(`https?://(?:b23\.tv|bili2233\.cn)/[0-9A-Za-z_-]+`)
	biliVideoURLRe     = regexp.MustCompile(`https?://(?:www\.|m\.)?bilibili\.com/video/((?:BV[0-9A-Za-z]{10}|av\d+))[^\s"'<>]*`)
	bvidPattern        = regexp.MustCompile(`\bBV[0-9A-Za-z]{10}\b`)
	biliAVIDPattern    = regexp.MustCompile(`(?i)\bav(\d+)\b`)
)

// BlobUploader stores a downloaded MP4 stream in the Kernel blob store.
type BlobUploader interface {
	Upload(ctx context.Context, mimeType string, data []byte) (protocol.MediaRef, error)
}

// Result holds enriched Bilibili video metadata, canonical URL, and optional uploaded MP4 video ref.
type Result struct {
	BVID         string
	CanonicalURL string
	Title        string
	CardText     string
	Video        *protocol.MediaRef
}

type cachedEntry struct {
	result    Result
	expiresAt time.Time
}

// Options configures a Bilibili Resolver.
type Options struct {
	APIBase       string
	HTTPClient    *http.Client
	MaxVideoBytes int64
	Logger        *slog.Logger
	Now           func() time.Time
}

// Resolver resolves b23.tv short links and Bilibili video URLs into metadata, hot comments,
// and full progressive MP4 video blobs without duration truncation.
type Resolver struct {
	apiBase       string
	httpClient    *http.Client
	maxVideoBytes int64
	logger        *slog.Logger
	now           func() time.Time

	cookieMu      sync.Mutex
	cookieReadyAt time.Time

	cacheMu sync.RWMutex
	cache   map[string]cachedEntry
}

func NewResolver(opts Options) *Resolver {
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBase), "/")
	if apiBase == "" {
		apiBase = defaultAPIBase
	}
	hc := opts.HTTPClient
	if hc == nil {
		jar, _ := cookiejar.New(nil)
		hc = &http.Client{
			Timeout: videoDownloadTimeout,
			Jar:     jar,
		}
	} else if hc.Jar == nil {
		jar, _ := cookiejar.New(nil)
		cloned := *hc
		cloned.Jar = jar
		hc = &cloned
	}
	maxBytes := opts.MaxVideoBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxVideoBytes
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Resolver{
		apiBase:       apiBase,
		httpClient:    hc,
		maxVideoBytes: maxBytes,
		logger:        logger.With("component", "bilibili.resolver"),
		now:           nowFn,
		cache:         make(map[string]cachedEntry),
	}
}

// ContainsLink reports whether rawText contains a Bilibili short link or video URL.
func ContainsLink(rawText string) bool {
	if strings.TrimSpace(rawText) == "" {
		return false
	}
	return b23ShortURLPattern.MatchString(rawText) || biliVideoURLRe.MatchString(rawText)
}

// Resolve inspects rawText (URL or message text) for a Bilibili video link and returns enriched metadata + optional video blob.
func (r *Resolver) Resolve(ctx context.Context, rawText string, blobs BlobUploader) (Result, bool) {
	if r == nil || strings.TrimSpace(rawText) == "" {
		return Result{}, false
	}

	vid, page, ok := r.extractVideoTarget(ctx, rawText)
	if !ok {
		return Result{}, false
	}

	cacheKey := strings.ToLower(vid) + ":p" + strconv.Itoa(page)
	if cached, hit := r.getCached(cacheKey); hit && (cached.Video != nil || blobs == nil) {
		return cached, true
	}

	r.ensureCookies(ctx, false)

	vdata, ok := r.fetchVideoView(ctx, vid)
	if !ok {
		return Result{}, false
	}

	bvid := strings.TrimSpace(vdata.BVID)
	if bvid == "" {
		bvid = vid
	}
	pageIdx := page
	if len(vdata.Pages) > 0 && pageIdx > len(vdata.Pages) {
		pageIdx = len(vdata.Pages)
	}
	if pageIdx < 1 {
		pageIdx = 1
	}

	cid := vdata.CID
	partTitle := ""
	partDuration := vdata.Duration
	if len(vdata.Pages) >= pageIdx {
		p := vdata.Pages[pageIdx-1]
		if p.CID > 0 {
			cid = p.CID
		}
		if p.Duration > 0 {
			partDuration = p.Duration
		}
		if len(vdata.Pages) > 1 {
			partTitle = strings.TrimSpace(p.Part)
		}
	}

	var (
		wg       sync.WaitGroup
		comments []string
		videoRef *protocol.MediaRef
	)
	if vdata.AID > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			comments = r.fetchHotComments(cCtx, vdata.AID, 5)
		}()
	}
	if blobs != nil && cid > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vCtx, cancel := context.WithTimeout(ctx, videoDownloadTimeout)
			defer cancel()
			videoRef = r.fetchAndUploadVideo(vCtx, bvid, cid, blobs)
		}()
	}
	wg.Wait()

	canonicalURL := "https://www.bilibili.com/video/" + bvid
	if pageIdx > 1 {
		canonicalURL += "?p=" + strconv.Itoa(pageIdx)
	}

	title := strings.TrimSpace(vdata.Title)
	owner := strings.TrimSpace(vdata.Owner.Name)
	if owner == "" {
		owner = "未知UP主"
	}
	tname := strings.TrimSpace(vdata.TName)
	if tname == "" {
		tname = "综合"
	}
	desc := collapseWhitespace(vdata.Desc)
	if desc == "-" {
		desc = ""
	}
	desc = truncateRunes(desc, 240)

	partSuffix := ""
	if partTitle != "" {
		partSuffix = fmt.Sprintf(" (P%d/%d: %s)", pageIdx, len(vdata.Pages), partTitle)
	}

	infoParts := []string{
		fmt.Sprintf("《%s》%s", title, partSuffix),
		"UP主:" + owner,
		"BV号:" + bvid,
		fmt.Sprintf("分区:%s 时长:%s 播放:%s 弹幕:%s 点赞:%s",
			tname,
			formatDuration(partDuration),
			formatCount(vdata.Stat.View),
			formatCount(vdata.Stat.Danmaku),
			formatCount(vdata.Stat.Like),
		),
	}
	if desc != "" {
		infoParts = append(infoParts, "简介:"+desc)
	}
	if len(comments) > 0 {
		infoParts = append(infoParts, "高赞热评: "+strings.Join(comments, " ; "))
	}

	header := "[B站视频分享"
	if videoRef != nil {
		header += " | 已载入原片"
	}
	cardText := header + " | " + strings.Join(infoParts, " | ") + "]"

	res := Result{
		BVID:         bvid,
		CanonicalURL: canonicalURL,
		Title:        title,
		CardText:     cardText,
		Video:        videoRef,
	}
	r.putCached(cacheKey, res)
	r.putCached(strings.ToLower(bvid)+":p"+strconv.Itoa(pageIdx), res)

	var videoBytes int64
	if videoRef != nil {
		videoBytes = videoRef.SizeBytes
	}
	r.logger.Info("resolved bilibili share",
		"bvid", bvid,
		"page", pageIdx,
		"comments", len(comments),
		"has_video", videoRef != nil,
		"video_bytes", videoBytes,
	)
	return res, true
}

func (r *Resolver) extractVideoTarget(ctx context.Context, rawText string) (string, int, bool) {
	expanded := rawText
	if shortURL := b23ShortURLPattern.FindString(rawText); shortURL != "" {
		if resolved := r.resolveShortLink(ctx, shortURL); resolved != "" {
			expanded = expanded + " " + resolved
		}
	}

	if m := biliVideoURLRe.FindStringSubmatch(expanded); len(m) >= 2 {
		fullURL := m[0]
		vid := normalizeID(m[1])
		return vid, parsePageParam(fullURL), true
	}
	if bvid := bvidPattern.FindString(expanded); bvid != "" {
		return normalizeID(bvid), parsePageParam(expanded), true
	}
	if m := biliAVIDPattern.FindStringSubmatch(expanded); len(m) >= 2 && strings.Contains(strings.ToLower(expanded), "bilibili") {
		return "av" + m[1], parsePageParam(expanded), true
	}
	return "", 0, false
}

func (r *Resolver) resolveShortLink(ctx context.Context, shortURL string) string {
	rCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	// Stop at the first redirect to read Location directly without triggering Bilibili's 412 HTML anti-bot check.
	noRedirectClient := *r.httpClient
	noRedirectClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	req, err := http.NewRequestWithContext(rCtx, http.MethodGet, shortURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", biliUserAgent)

	resp, err := noRedirectClient.Do(req)
	if err != nil {
		r.logger.Warn("resolve b23 short link failed", "url", shortURL, "err", err)
		return ""
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if loc := strings.TrimSpace(resp.Header.Get("Location")); loc != "" {
		if resolved, err := req.URL.Parse(loc); err == nil {
			return resolved.String()
		}
		return loc
	}
	if resp.Request != nil && resp.Request.URL != nil {
		return resp.Request.URL.String()
	}
	return ""
}

func (r *Resolver) ensureCookies(ctx context.Context, force bool) {
	r.cookieMu.Lock()
	defer r.cookieMu.Unlock()

	now := r.now()
	if !force && !r.cookieReadyAt.IsZero() && now.Sub(r.cookieReadyAt) < biliCookieTTL {
		return
	}

	cCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cCtx, http.MethodGet, r.apiBase+"/x/frontend/finger/spi", nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", biliUserAgent)
	req.Header.Set("Referer", "https://www.bilibili.com/")

	resp, err := r.httpClient.Do(req)
	if err != nil {
		r.logger.Debug("fetch bilibili buvid spi failed", "err", err)
		return
	}
	defer resp.Body.Close()

	var payload struct {
		Data struct {
			B3 string `json:"b_3"`
			B4 string `json:"b_4"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload); err != nil {
		return
	}
	if r.httpClient.Jar != nil {
		if u, err := url.Parse(r.apiBase); err == nil {
			domain := ""
			if strings.HasSuffix(strings.ToLower(u.Hostname()), "bilibili.com") {
				domain = ".bilibili.com"
			}
			var cookies []*http.Cookie
			if b3 := strings.TrimSpace(payload.Data.B3); b3 != "" {
				cookies = append(cookies, &http.Cookie{Name: "buvid3", Value: b3, Path: "/", Domain: domain})
			}
			if b4 := strings.TrimSpace(payload.Data.B4); b4 != "" {
				cookies = append(cookies, &http.Cookie{Name: "buvid4", Value: b4, Path: "/", Domain: domain})
			}
			if len(cookies) > 0 {
				r.httpClient.Jar.SetCookies(u, cookies)
				r.cookieReadyAt = now
			}
		}
	}
}

type viewData struct {
	BVID     string `json:"bvid"`
	AID      int64  `json:"aid"`
	CID      int64  `json:"cid"`
	Title    string `json:"title"`
	Desc     string `json:"desc"`
	TName    string `json:"tname"`
	Duration int    `json:"duration"`
	Owner    struct {
		Name string `json:"name"`
	} `json:"owner"`
	Stat struct {
		View    int64 `json:"view"`
		Danmaku int64 `json:"danmaku"`
		Like    int64 `json:"like"`
	} `json:"stat"`
	Pages []struct {
		CID      int64  `json:"cid"`
		Part     string `json:"part"`
		Duration int    `json:"duration"`
	} `json:"pages"`
}

func (r *Resolver) fetchVideoView(ctx context.Context, vid string) (viewData, bool) {
	q := url.Values{}
	if strings.HasPrefix(strings.ToUpper(vid), "BV") {
		q.Set("bvid", normalizeID(vid))
	} else if strings.HasPrefix(strings.ToLower(vid), "av") {
		q.Set("aid", vid[2:])
	} else {
		return viewData{}, false
	}

	endpoint := r.apiBase + "/x/web-interface/view?" + q.Encode()
	for attempt := range 2 {
		vCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(vCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			cancel()
			return viewData{}, false
		}
		req.Header.Set("User-Agent", biliUserAgent)
		req.Header.Set("Referer", "https://www.bilibili.com/")

		resp, err := r.httpClient.Do(req)
		if err != nil {
			cancel()
			r.logger.Debug("bilibili view request failed", "vid", vid, "err", err)
			if attempt == 0 {
				r.ensureCookies(ctx, true)
			}
			continue
		}
		status := resp.StatusCode
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		_ = resp.Body.Close()
		cancel()

		if status == http.StatusPreconditionFailed && attempt == 0 {
			r.ensureCookies(ctx, true)
			continue
		}
		if readErr != nil || status != http.StatusOK {
			return viewData{}, false
		}

		var env struct {
			Code int      `json:"code"`
			Data viewData `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil || env.Code != 0 || strings.TrimSpace(env.Data.Title) == "" {
			return viewData{}, false
		}
		return env.Data, true
	}
	return viewData{}, false
}

func (r *Resolver) fetchHotComments(ctx context.Context, aid int64, topN int) []string {
	q := url.Values{}
	q.Set("type", "1")
	q.Set("oid", strconv.FormatInt(aid, 10))
	q.Set("sort", "1")
	q.Set("ps", strconv.Itoa(topN))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.apiBase+"/x/v2/reply?"+q.Encode(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", biliUserAgent)
	req.Header.Set("Referer", "https://www.bilibili.com/")

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var env struct {
		Code int `json:"code"`
		Data struct {
			Replies []struct {
				Like   int64 `json:"like"`
				Member struct {
					Uname string `json:"uname"`
				} `json:"member"`
				Content struct {
					Message string `json:"message"`
				} `json:"content"`
			} `json:"replies"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&env); err != nil || env.Code != 0 {
		return nil
	}

	out := make([]string, 0, min(topN, len(env.Data.Replies)))
	for _, rep := range env.Data.Replies {
		if len(out) >= topN {
			break
		}
		msg := collapseWhitespace(rep.Content.Message)
		if msg == "" {
			continue
		}
		uname := strings.TrimSpace(rep.Member.Uname)
		if uname == "" {
			uname = "网友"
		}
		msg = truncateRunes(msg, 90)
		out = append(out, fmt.Sprintf("%d.@%s(👍%s):“%s”", len(out)+1, uname, formatCount(rep.Like), msg))
	}
	return out
}

func (r *Resolver) fetchAndUploadVideo(ctx context.Context, bvid string, cid int64, blobs BlobUploader) *protocol.MediaRef {
	q := url.Values{}
	q.Set("bvid", bvid)
	q.Set("cid", strconv.FormatInt(cid, 10))
	q.Set("qn", "16")
	q.Set("fnval", "1")
	q.Set("platform", "html5")
	q.Set("high_quality", "0")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.apiBase+"/x/player/playurl?"+q.Encode(), nil)
	if err != nil {
		return nil
	}
	referer := "https://www.bilibili.com/video/" + bvid
	req.Header.Set("User-Agent", biliUserAgent)
	req.Header.Set("Referer", referer)

	resp, err := r.httpClient.Do(req)
	if err != nil {
		r.logger.Warn("bilibili playurl failed", "bvid", bvid, "err", err)
		return nil
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		r.logger.Warn("bilibili playurl bad status", "bvid", bvid, "status", resp.StatusCode, "err", readErr)
		return nil
	}

	var env struct {
		Code int `json:"code"`
		Data struct {
			DURL []struct {
				URL       string   `json:"url"`
				BackupURL []string `json:"backup_url"`
				Size      int64    `json:"size"`
			} `json:"durl"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Code != 0 || len(env.Data.DURL) == 0 {
		r.logger.Warn("bilibili playurl empty durl", "bvid", bvid, "code", env.Code)
		return nil
	}

	d0 := env.Data.DURL[0]
	if d0.Size > 0 && d0.Size > r.maxVideoBytes {
		r.logger.Info("skipping oversized bilibili video stream", "bvid", bvid, "size_bytes", d0.Size, "limit", r.maxVideoBytes)
		return nil
	}

	mirrors := make([]string, 0, 1+len(d0.BackupURL))
	if u := strings.TrimSpace(d0.URL); u != "" {
		mirrors = append(mirrors, u)
	}
	for _, u := range d0.BackupURL {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			mirrors = append(mirrors, trimmed)
		}
	}

	for i, streamURL := range mirrors {
		if i >= 3 {
			break
		}
		vReq, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
		if err != nil {
			continue
		}
		vReq.Header.Set("User-Agent", biliUserAgent)
		vReq.Header.Set("Referer", referer)

		vResp, err := r.httpClient.Do(vReq)
		if err != nil {
			r.logger.Warn("bilibili video stream request failed", "bvid", bvid, "attempt", i+1, "err", err)
			continue
		}
		if vResp.StatusCode < 200 || vResp.StatusCode >= 300 {
			_ = vResp.Body.Close()
			r.logger.Warn("bilibili video stream non-2xx", "bvid", bvid, "attempt", i+1, "status", vResp.StatusCode)
			continue
		}
		data, err := readLimited(vResp.Body, r.maxVideoBytes)
		_ = vResp.Body.Close()
		if err != nil || len(data) == 0 {
			r.logger.Warn("download bilibili video stream failed", "bvid", bvid, "attempt", i+1, "err", err)
			continue
		}

		ref, err := blobs.Upload(ctx, "video/mp4", data)
		if err != nil {
			r.logger.Warn("upload bilibili video blob failed", "bvid", bvid, "err", err)
			return nil
		}
		return &ref
	}
	return nil
}

func (r *Resolver) getCached(key string) (Result, bool) {
	r.cacheMu.RLock()
	entry, ok := r.cache[key]
	r.cacheMu.RUnlock()
	if !ok || r.now().After(entry.expiresAt) {
		return Result{}, false
	}
	return entry.result, true
}

func (r *Resolver) putCached(key string, res Result) {
	r.cacheMu.Lock()
	if len(r.cache) >= biliMaxCacheItems {
		now := r.now()
		for k, v := range r.cache {
			if now.After(v.expiresAt) {
				delete(r.cache, k)
			}
		}
		if len(r.cache) >= biliMaxCacheItems {
			clear(r.cache)
		}
	}
	r.cache[key] = cachedEntry{
		result:    res,
		expiresAt: r.now().Add(biliResultCacheTTL),
	}
	r.cacheMu.Unlock()
}

func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxVideoBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("media exceeds limit of %d bytes", maxBytes)
	}
	return data, nil
}

func normalizeID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) >= 2 && strings.EqualFold(id[:2], "bv") {
		return "BV" + id[2:]
	}
	return strings.ToLower(id)
}

func parsePageParam(raw string) int {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return 1
	}
	p, err := strconv.Atoi(u.Query().Get("p"))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

func formatDuration(sec int) string {
	if sec <= 0 {
		return "00:00"
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func formatCount(n int64) string {
	if n >= 10000 {
		return fmt.Sprintf("%.1f万", float64(n)/10000.0)
	}
	return strconv.FormatInt(n, 10)
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "..."
}
