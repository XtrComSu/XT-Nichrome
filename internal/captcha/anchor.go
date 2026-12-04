package captcha

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// anchorExpr locates the widget's clickable box. It searches, in order: the
// anchor iframe for each family, the Turnstile element inside its (possibly
// nested) shadow roots, then any element whose class names a widget. The widget
// may be scrolled into view first, and the returned rect is re-measured after
// scrolling.
const anchorExpr = `(function(family){
	function rectOf(el){
		var r = el.getBoundingClientRect();
		return {x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height), top: r.top, left: r.left, bottom: r.bottom, right: r.right};
	}
	function visible(r){ return r.w > 4 && r.h > 4; }
	function bring(el, r){
		if (r.top < 2 || r.left < 2 || r.bottom > innerHeight - 2 || r.right > innerWidth - 2) {
			try { el.scrollIntoView({block:"center", inline:"center", behavior:"instant"}); } catch (e) {}
			return rectOf(el);
		}
		return r;
	}
	function pack(el, r, how){
		r = bring(el, r);
		return JSON.stringify({found: visible(r), x: r.x, y: r.y, w: r.w, h: r.h, how: how});
	}
	function matchFrame(src, family){
		src = String(src || "").toLowerCase();
		if (family === "recaptcha-v2" || family === "recaptcha-v3") {
			return src.indexOf("recaptcha/api2/anchor") >= 0 || src.indexOf("recaptcha/enterprise/anchor") >= 0;
		}
		if (family === "hcaptcha") { return src.indexOf("hcaptcha.html") >= 0 || src.indexOf("newassets.hcaptcha.com") >= 0; }
		if (family === "turnstile") { return src.indexOf("challenges.cloudflare.com") >= 0; }
		if (family === "arkose-funcaptcha") { return src.indexOf("arkoselabs") >= 0 || src.indexOf("funcaptcha") >= 0; }
		return /recaptcha|hcaptcha|turnstile|arkose|funcaptcha/.test(src);
	}
	// 1. Direct iframe, main document.
	var frames = document.querySelectorAll("iframe");
	for (var i = 0; i < frames.length; i++) {
		var src = frames[i].getAttribute("src") || "";
		if (!matchFrame(src, family)) continue;
		var r = rectOf(frames[i]);
		if (!visible(r)) continue;
		return pack(frames[i], r, "iframe");
	}
	// 2. Inside open shadow roots, walking arbitrarily deep (Turnstile mounts a
	//    div whose shadow root holds the button; some sites nest two levels).
	var visits = 0;
	function walk(root, depth){
		if (depth > 4 || visits > 400) return null;
		var kids;
		try { kids = root.querySelectorAll("*"); } catch (e) { return null; }
		for (var i = 0; i < kids.length && i < 2000; i++) {
			visits++;
			var el = kids[i];
			var sr = el.shadowRoot;
			if (sr) {
				var inner = walk(sr, depth + 1);
				if (inner) return inner;
			}
			if ((el.tagName || "").toUpperCase() === "IFRAME") {
				var s = el.getAttribute("src") || "";
				if (matchFrame(s, family)) {
					var rr = rectOf(el);
					if (visible(rr)) return pack(el, rr, "shadow-iframe");
				}
			}
		}
		return null;
	}
	var viaShadow = walk(document, 0);
	if (viaShadow) return viaShadow;
	// 3. Container element fallback: click the box the widget occupies.
	var selectors = ["#cf-turnstile", ".cf-turnstile", "[data-sitekey]", ".g-recaptcha", "#g-recaptcha",
		".h-captcha", "#h-captcha", "[data-hcaptcha-widget-id]", ".funcaptcha", "#funcaptcha"];
	for (var s2 = 0; s2 < selectors.length; s2++) {
		var el2 = document.querySelector(selectors[s2]);
		if (!el2) continue;
		var r2 = rectOf(el2);
		if (!visible(r2)) continue;
		return pack(el2, r2, "container:" + selectors[s2]);
	}
	return JSON.stringify({found:false});
})(%s)`

// anchorResult mirrors anchorExpr.
type anchorResult struct {
	Found bool   `json:"found"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	W     int    `json:"w"`
	H     int    `json:"h"`
	How   string `json:"how"`
}

// locateAnchor finds the widget box for a family. A visually hidden or
// zero-sized widget yields Anchor{Found:false} rather than an error, because an
// invisible variant is a legitimate state that routes to pass-through.
func locateAnchor(ctx context.Context, page CDPPage, f Family) (Anchor, string, error) {
	expr := fmt.Sprintf(anchorExpr, jsonString(string(f)))
	var raw string
	if apiErr := page.Evaluate(ctx, expr, &raw); apiErr != nil {
		return Anchor{}, "", apiErr
	}
	var ar anchorResult
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &ar); err != nil {
			return Anchor{}, "", fmt.Errorf("captcha: anchor probe returned unparseable JSON: %w", err)
		}
	}
	if !ar.Found {
		return Anchor{}, ar.How, nil
	}
	return Anchor{X: ar.X, Y: ar.Y, W: ar.W, H: ar.H, Found: true}, ar.How, nil
}

// frameInfo is one frame from Page.getFrameTree plus the metadata the challenge
// path needs.
type frameInfo struct {
	ID             string `json:"id"`
	ParentID       string `json:"parentId"`
	URL            string `json:"url"`
	Name           string `json:"name"`
	SecurityOrigin string `json:"securityOrigin"`
}

// getFrameTree walks the CDP frame tree into a flat slice.
func getFrameTree(ctx context.Context, page CDPPage) ([]frameInfo, error) {
	var res struct {
		FrameTree json.RawMessage `json:"frameTree"`
	}
	if err := page.Call(ctx, "Page.getFrameTree", struct{}{}, &res); err != nil {
		return nil, err
	}
	if len(res.FrameTree) == 0 {
		return nil, nil
	}
	var node struct {
		Frame struct {
			ID             string `json:"id"`
			ParentID       string `json:"parentId"`
			URL            string `json:"url"`
			Name           string `json:"name"`
			SecurityOrigin string `json:"securityOrigin"`
		} `json:"frame"`
		ChildFrames []json.RawMessage `json:"childFrames"`
	}
	if err := json.Unmarshal(res.FrameTree, &node); err != nil {
		return nil, fmt.Errorf("captcha: unparseable frame tree: %w", err)
	}
	var out []frameInfo
	var walk func(n struct {
		Frame struct {
			ID             string `json:"id"`
			ParentID       string `json:"parentId"`
			URL            string `json:"url"`
			Name           string `json:"name"`
			SecurityOrigin string `json:"securityOrigin"`
		} `json:"frame"`
		ChildFrames []json.RawMessage `json:"childFrames"`
	})
	walk = func(n struct {
		Frame struct {
			ID             string `json:"id"`
			ParentID       string `json:"parentId"`
			URL            string `json:"url"`
			Name           string `json:"name"`
			SecurityOrigin string `json:"securityOrigin"`
		} `json:"frame"`
		ChildFrames []json.RawMessage `json:"childFrames"`
	}) {
		out = append(out, frameInfo{
			ID:             n.Frame.ID,
			ParentID:       n.Frame.ParentID,
			URL:            n.Frame.URL,
			Name:           n.Frame.Name,
			SecurityOrigin: n.Frame.SecurityOrigin,
		})
		for _, raw := range n.ChildFrames {
			var child struct {
				Frame struct {
					ID             string `json:"id"`
					ParentID       string `json:"parentId"`
					URL            string `json:"url"`
					Name           string `json:"name"`
					SecurityOrigin string `json:"securityOrigin"`
				} `json:"frame"`
				ChildFrames []json.RawMessage `json:"childFrames"`
			}
			if json.Unmarshal(raw, &child) != nil {
				continue
			}
			walk(child)
		}
	}
	walk(node)
	return out, nil
}

// challengeFrameMarkers are the URL fragments that identify a challenge frame
// (as opposed to the checkbox anchor frame).
func challengeFrameMarkers(f Family) []string {
	switch f {
	case FamRecaptchaV2, FamRecaptchaV3:
		return []string{"recaptcha/api2/bframe", "recaptcha/enterprise/bframe"}
	case FamHCaptcha:
		return []string{"hcaptcha.html", "challenge"}
	case FamTurnstile:
		return []string{"challenges.cloudflare.com"}
	case FamArkose:
		return []string{"arkoselabs", "funcaptcha"}
	}
	return []string{"bframe", "challenge"}
}

// findChallengeFrame returns the first frame whose URL matches the family's
// challenge markers, skipping the top frame.
func findChallengeFrame(frames []frameInfo, f Family) (frameInfo, bool) {
	markers := challengeFrameMarkers(f)
	// Prefer a frame that is not the anchor.
	for _, fr := range frames {
		if fr.ParentID == "" {
			continue
		}
		low := strings.ToLower(fr.URL)
		for _, m := range markers {
			if strings.Contains(low, strings.ToLower(m)) {
				if strings.Contains(low, "anchor") {
					continue
				}
				return fr, true
			}
		}
	}
	return frameInfo{}, false
}

// frameIframeSrcs lists the frame URLs for ChallengeState.
func frameIframeSrcs(frames []frameInfo) []string {
	var out []string
	for _, fr := range frames {
		if fr.ParentID == "" || fr.URL == "" {
			continue
		}
		out = append(out, fr.URL)
	}
	return out
}
