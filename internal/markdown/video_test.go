package markdown

import (
	"strings"
	"testing"
)

func TestRender_MarkdownVideo(t *testing.T) {
	tests := []struct {
		name string
		md   string
		want string
	}{
		{"mp4", `![cap](/uploads/a.mp4)`, `<figure class="video-figure"><video controls="" playsinline="" preload="metadata" src="/uploads/a.mp4"></video><figcaption>cap</figcaption></figure>`},
		{"webm", `![](/uploads/a.webm)`, `<figure class="video-figure"><video controls="" playsinline="" preload="metadata" src="/uploads/a.webm"></video></figure>`},
		{"URL and caption", `![**説明** &amp; &lt;b&gt;](https://example.com/a.WEBM?x=1&y=2#t=3)`, `<figure class="video-figure"><video controls="" playsinline="" preload="metadata" src="https://example.com/a.WEBM?x=1&amp;y=2#t=3"></video><figcaption>説明 &amp; &lt;b&gt;</figcaption></figure>`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.TrimSpace(mustRender(t, tt.md).HTML); got != tt.want {
				t.Errorf("HTML = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRender_MarkdownVideoSurroundingContent(t *testing.T) {
	res := mustRender(t, "前 ![動画](/uploads/a.mp4) 後\n\n![画像](/uploads/photo.png?file=a.mp4#b.webm)")
	assertContains(t, res.HTML, `<p>前 </p>`, `<figure class="video-figure">`, `<p> 後</p>`, `<img src="/uploads/photo.png?file=a.mp4#b.webm" alt="画像">`)
}

func TestRender_RawVideo(t *testing.T) {
	res := mustRender(t, `<figure class="video-figure"><video controls playsinline preload="auto" src="/uploads/a.mp4" poster="/uploads/poster.jpg" width="640" height="360" class="video-player"><source src="http://example.com/b.webm" type="video/webm"></video></figure>

<video controls class="wide media-player"><source src="/uploads/a.mp4" type="video/mp4"></video>`)
	assertContains(t, res.HTML,
		`<figure class="video-figure"><video controls="" playsinline="" preload="auto" src="/uploads/a.mp4" poster="/uploads/poster.jpg" width="640" height="360" class="video-player">`,
		`<source src="http://example.com/b.webm" type="video/webm">`,
		`<video controls="" class="wide media-player"><source src="/uploads/a.mp4" type="video/mp4"></video>`)
}

func TestRender_VideoSanitizesURLsAndAttributes(t *testing.T) {
	res := mustRender(t, `![危険](javascript:alert.mp4)

![危険](//example.com/a.webm)

<video controls onerror="alert(1)" autoplay preload="invalid" src="java&#x09;script:alert(1)" poster="javascript:alert(1)" width="bad"><source src="javascript:alert(1)" type="video/mp4"><source src="//example.com/a.webm" type="text/html"></video>

<video controls src="/uploads/a.mp4" onloadeddata="alert(1)"><source src="/uploads/b.webm" type="text/html" onerror="alert(1)"></video>`)
	assertContains(t, res.HTML, `<video controls=""><source type="video/mp4"></video>`, `<video controls="" src="/uploads/a.mp4"><source src="/uploads/b.webm"></video>`)
	for _, forbidden := range []string{`class="video-figure"`, `javascript:`, `autoplay`, `onerror`, `onloadeddata`, `poster=`, `preload=`, `width=`, `type="text/html"`} {
		if strings.Contains(res.HTML, forbidden) {
			t.Errorf("output contains %q\noutput:\n%s", forbidden, res.HTML)
		}
	}
}
