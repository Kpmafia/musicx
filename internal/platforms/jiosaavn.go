/*
 * JioSaavn audio fallback adapted from the AloneX fallback implementation.
 * Uses the public JioSaavn API; no API key is required.
 */
package platforms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Laky-64/gologging"
	"github.com/amarnathcjd/gogram/telegram"
	state "main/internal/core/models"
)

const (
	jioAPI                              = "https://www.jiosaavn.com/api.php"
	saavnDevAPI                         = "https://saavn.dev/api"
	PlatformJioSaavn state.PlatformName = "JioSaavn"
)

type JioSaavnPlatform struct{ client *http.Client }

var jioNoise = regexp.MustCompile(`(?i)\b(full\s+song|official|video|audio|lyrics?|hd|4k|mv|visualizer|lofi|reverb|slowed)\b`)
var jioBrackets = regexp.MustCompile(`(\([^)]*\)|\[[^\]]*\]|\{[^}]*\})`)
var jioSpaces = regexp.MustCompile(`\s+`)

func init()                                                             { Register(5, &JioSaavnPlatform{client: &http.Client{Timeout: 25 * time.Second}}) }
func (p *JioSaavnPlatform) Name() state.PlatformName                    { return PlatformJioSaavn }
func (p *JioSaavnPlatform) CanSearch() bool                             { return false }
func (p *JioSaavnPlatform) Search(string, bool) ([]*state.Track, error) { return nil, nil }
func (p *JioSaavnPlatform) CanGetTracks(string) bool                    { return false }
func (p *JioSaavnPlatform) GetTracks(string, bool) ([]*state.Track, error) {
	return nil, errors.New("JioSaavn is an audio fallback only")
}
func (p *JioSaavnPlatform) CanDownload(source state.PlatformName) bool {
	return source == PlatformYouTube
}
func (p *JioSaavnPlatform) Download(ctx context.Context, track *state.Track, _ *telegram.NewMessage) (string, error) {
	if track == nil || track.Video {
		return "", errors.New("JioSaavn fallback supports audio only")
	}
	if cached := findFile(track); cached != "" {
		return cached, nil
	}
	queries := jioQueries(track.Title)
	if len(queries) == 0 {
		return "", errors.New("empty JioSaavn search query")
	}
	// Try the maintained Saavn.dev API first. Its search response commonly
	// includes ready-to-use download URLs, avoiding the legacy encrypted URL flow.
	for _, q := range queries {
		items, err := p.searchSaavnDev(ctx, q)
		if err != nil {
			gologging.DebugF("[JioSaavn] Saavn.dev search failed for %q: %v", q, err)
			continue
		}
		// Do not reject a candidate solely because duration metadata differs:
		// YouTube/JioSaavn versions often have different intros or edits.
		// A playable URL is more useful than a strict duration match.
		for _, item := range items {
			if !jioDurationMatches(track.Duration, item) {
				gologging.DebugF("[JioSaavn] trying duration-mismatched candidate %q", strAt(item, "name"))
			}
			stream, err := p.saavnDevDownloadURL(ctx, item)
			if err != nil || stream == "" {
				gologging.DebugF("[JioSaavn] Saavn.dev URL resolve failed for %q: %v", strAt(item, "name"), err)
				continue
			}
			path, err := p.downloadConvert(ctx, stream, track)
			if err == nil {
				gologging.InfoF("[JioSaavn] downloaded %q through Saavn.dev", track.Title)
				return path, nil
			}
			gologging.DebugF("[JioSaavn] Saavn.dev audio download failed: %v", err)
		}
	}

	// Fall back to JioSaavn's legacy public API if Saavn.dev has no playable result.
	seen := map[string]bool{}
	for _, q := range queries {
		items, err := p.search(ctx, q)
		if err != nil {
			gologging.DebugF("[JioSaavn] legacy search failed for %q: %v", q, err)
			continue
		}
		for _, item := range items {
			id := strAt(item, "id")
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			details, err := p.details(ctx, item)
			if err != nil || details == nil {
				gologging.DebugF("[JioSaavn] legacy details failed for %q: %v", id, err)
				continue
			}
			more, _ := details["more_info"].(map[string]any)
			dur := intValue(more["duration"])
			if dur == 0 {
				dur = intValue(details["duration"])
			}
			if !jioDurationsClose(track.Duration, dur) {
				gologging.DebugF("[JioSaavn] trying legacy candidate despite duration mismatch: %s", id)
			}
			encrypted := strAt(more, "encrypted_media_url")
			if encrypted == "" {
				encrypted = strAt(details, "encrypted_media_url")
			}
			if encrypted == "" {
				continue
			}
			stream, err := p.authURL(ctx, encrypted)
			if err != nil || stream == "" {
				gologging.DebugF("[JioSaavn] legacy auth URL failed for %q: %v", id, err)
				continue
			}
			path, err := p.downloadConvert(ctx, stream, track)
			if err == nil {
				gologging.InfoF("[JioSaavn] downloaded %q through legacy API", track.Title)
				return path, nil
			}
			gologging.DebugF("[JioSaavn] legacy audio download failed: %v", err)
		}
	}
	return "", errors.New("no playable JioSaavn match found (check JioSaavn API availability and Render logs)")
}

func jioQueries(title string) []string {
	cleaned := jioBrackets.ReplaceAllString(title, " ")
	cleaned = jioNoise.ReplaceAllString(cleaned, " ")
	cleaned = strings.NewReplacer("|", " ", "_", " ", "-", " ", "–", " ", "—", " ", "•", " ").Replace(cleaned)
	cleaned = strings.TrimSpace(jioSpaces.ReplaceAllString(cleaned, " "))
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(jioSpaces.ReplaceAllString(s, " "))
		k := strings.ToLower(s)
		if s != "" && !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
	}
	add(cleaned)
	words := strings.Fields(cleaned)
	if len(words) > 3 {
		add(strings.Join(words[:3], " "))
	}
	return out
}
func (p *JioSaavnPlatform) api(ctx context.Context, method string, params url.Values, form url.Values, dst any) error {
	u := jioAPI + "?" + params.Encode()
	var req *http.Request
	var err error
	if method == http.MethodPost {
		req, err = http.NewRequestWithContext(ctx, method, u, strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	} else {
		req, err = http.NewRequestWithContext(ctx, method, u, nil)
	}
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/124.0 Safari/537.36")
	req.Header.Set("Referer", "https://www.jiosaavn.com/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("JioSaavn HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

// searchSaavnDev queries a maintained public JioSaavn API. The response
// shape is {success:true,data:{results:[...]}}; tolerate a few API variants.
func (p *JioSaavnPlatform) searchSaavnDev(ctx context.Context, q string) ([]map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, saavnDevAPI+"/search/songs?query="+url.QueryEscape(q), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; MusicBot/1.0)")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Saavn.dev HTTP %d", resp.StatusCode)
	}
	var root map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&root); err != nil {
		return nil, err
	}
	data, _ := root["data"].(map[string]any)
	var values []any
	if data != nil {
		values, _ = data["results"].([]any)
		if len(values) == 0 {
			values, _ = data["songs"].([]any)
		}
	}
	if len(values) == 0 {
		values, _ = root["results"].([]any)
	}
	if len(values) == 0 {
		values, _ = root["songs"].([]any)
	}
	out := make([]map[string]any, 0, len(values))
	for _, value := range values {
		if item, ok := value.(map[string]any); ok {
			out = append(out, item)
		}
	}
	return out, nil
}

func (p *JioSaavnPlatform) saavnDevDownloadURL(ctx context.Context, item map[string]any) (string, error) {
	if stream := bestSaavnDevURL(item); stream != "" {
		return stream, nil
	}
	id := strAt(item, "id")
	if id == "" {
		return "", errors.New("search result has no song id or download URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, saavnDevAPI+"/songs/"+url.PathEscape(id), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; MusicBot/1.0)")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Saavn.dev song details HTTP %d", resp.StatusCode)
	}
	var root map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&root); err != nil {
		return "", err
	}
	data, _ := root["data"].(map[string]any)
	if data != nil {
		if songs, ok := data["songs"].([]any); ok && len(songs) > 0 {
			if song, ok := songs[0].(map[string]any); ok {
				if stream := bestSaavnDevURL(song); stream != "" {
					return stream, nil
				}
			}
		}
		if stream := bestSaavnDevURL(data); stream != "" {
			return stream, nil
		}
	}
	return "", errors.New("Saavn.dev response contains no download URL")
}

func bestSaavnDevURL(item map[string]any) string {
	// API versions have returned both downloadUrl and download_url, as
	// strings, arrays of {quality,url}, or nested under data/song.
	for _, key := range []string{"downloadUrl", "download_url", "downloadUrls", "download_urls"} {
		switch value := item[key].(type) {
		case string:
			if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
				return value
			}
		case []any:
			best := ""
			for _, entry := range value {
				if m, ok := entry.(map[string]any); ok {
					candidate := strAt(m, "url")
					if strings.HasPrefix(candidate, "http://") || strings.HasPrefix(candidate, "https://") {
						best = candidate
					}
				}
			}
			if best != "" {
				return best
			}
		case map[string]any:
			if candidate := strAt(value, "url"); strings.HasPrefix(candidate, "http://") || strings.HasPrefix(candidate, "https://") {
				return candidate
			}
		}
	}
	for _, key := range []string{"song", "data"} {
		if nested, ok := item[key].(map[string]any); ok {
			if candidate := bestSaavnDevURL(nested); candidate != "" {
				return candidate
			}
		}
	}
	return ""
}

func jioDurationMatches(expected int, item map[string]any) bool {
	duration := intValue(item["duration"])
	if duration == 0 {
		duration = intValue(item["durationInSec"])
	}
	return jioDurationsClose(expected, duration)
}

func jioDurationsClose(expected, actual int) bool {
	if expected <= 0 || actual <= 0 {
		return true
	}
	delta := expected - actual
	if delta < 0 {
		delta = -delta
	}
	return delta <= 20 || float64(delta) <= float64(expected)*0.20
}

func (p *JioSaavnPlatform) search(ctx context.Context, q string) ([]map[string]any, error) {
	v := url.Values{"__call": {"autocomplete.get"}, "type": {"song"}, "limit": {"5"}, "query": {q}, "_format": {"json"}, "_marker": {"0"}, "cc": {"in"}, "includeMetaTags": {"1"}}
	var d map[string]any
	if err := p.api(ctx, http.MethodGet, v, nil, &d); err != nil {
		return nil, err
	}
	songs, _ := d["songs"].(map[string]any)
	data, _ := songs["data"].([]any)
	out := make([]map[string]any, 0, len(data))
	for _, x := range data {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}
func (p *JioSaavnPlatform) details(ctx context.Context, item map[string]any) (map[string]any, error) {
	raw := strAt(item, "url")
	token := strings.Trim(strings.TrimSpace(raw), "/")
	if i := strings.LastIndex(token, "/"); i >= 0 {
		token = token[i+1:]
	}
	if token == "" {
		token = strAt(item, "id")
	}
	if token == "" {
		return nil, errors.New("missing song token")
	}
	v := url.Values{"__call": {"webapi.get"}, "type": {"song"}, "token": {token}, "includeMetaTags": {"0"}, "ctx": {"web6dot0"}, "api_version": {"4"}, "_format": {"json"}, "_marker": {"0"}}
	var d map[string]any
	if err := p.api(ctx, http.MethodGet, v, nil, &d); err != nil {
		return nil, err
	}
	if arr, ok := d["songs"].([]any); ok && len(arr) > 0 {
		if m, ok := arr[0].(map[string]any); ok {
			return m, nil
		}
	}
	if d["more_info"] != nil || d["encrypted_media_url"] != nil {
		return d, nil
	}
	return nil, errors.New("song details missing")
}
func (p *JioSaavnPlatform) authURL(ctx context.Context, encrypted string) (string, error) {
	v := url.Values{"__call": {"song.generateAuthToken"}, "api_version": {"4"}, "_format": {"json"}, "ctx": {"web6dot0"}, "_marker": {"0"}}
	for _, bitrate := range []string{"320", "128"} {
		form := url.Values{"url": {encrypted}, "bitrate": {bitrate}}
		var d map[string]any
		if err := p.api(ctx, http.MethodPost, v, form, &d); err == nil {
			if s := strAt(d, "auth_url"); s != "" {
				return s, nil
			}
		}
	}
	return "", errors.New("could not resolve JioSaavn stream URL")
}
func (p *JioSaavnPlatform) downloadConvert(ctx context.Context, stream string, track *state.Track) (string, error) {
	if err := os.MkdirAll("downloads", 0755); err != nil {
		return "", err
	}
	base := getPath(track, "mp3")
	tmp := filepath.Join("downloads", "audio_"+track.ID+".jiosaavn.tmp.m4a")
	_ = os.Remove(tmp)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stream, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	// Music files can take longer than the short API lookup timeout.
	streamClient := &http.Client{Timeout: 2 * time.Minute}
	resp, err := streamClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("stream HTTP %d", resp.StatusCode)
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/html") || strings.Contains(contentType, "application/json") {
		return "", fmt.Errorf("stream returned non-audio content type %q", contentType)
	}
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	_, copyErr := ioCopyContext(ctx, f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", closeErr
	}
	if !fileExists(tmp) {
		_ = os.Remove(tmp)
		return "", errors.New("empty JioSaavn audio")
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-i", tmp, "-vn", "-codec:a", "libmp3lame", "-b:a", "192k", base)
	if output, err := cmd.CombinedOutput(); err == nil && fileExists(base) {
		_ = os.Remove(tmp)
		return base, nil
	} else {
		gologging.DebugF("[JioSaavn] ffmpeg conversion failed: %s", strings.TrimSpace(string(output)))
		_ = os.Remove(base)
	}
	fallback := getPath(track, "m4a")
	if err := os.Rename(tmp, fallback); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return fallback, nil
}
func ioCopyContext(ctx context.Context, dst *os.File, src interface{ Read([]byte) (int, error) }) (int64, error) {
	buf := make([]byte, 128*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, e := src.Read(buf)
		if n > 0 {
			w, we := dst.Write(buf[:n])
			total += int64(w)
			if we != nil {
				return total, we
			}
			if w != n {
				return total, errors.New("short write")
			}
		}
		if e != nil {
			if e.Error() == "EOF" {
				return total, nil
			}
			return total, e
		}
	}
}
func strAt(m map[string]any, k string) string { s, _ := m[k].(string); return strings.TrimSpace(s) }
func intValue(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	return 0
}
