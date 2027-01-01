// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

//go:build ignore

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
)

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "shared_spaces_driver: "+format+"\n", args...)
	os.Exit(1)
}

func check(step string, err error) {
	if err != nil {
		die("%s: %v", step, err)
	}
}

func findChrome() string {
	for _, c := range []string{strings.TrimSpace(os.Getenv("GLUE_CHROME_BIN")), "google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "headless-shell", "chrome"} {
		if p, err := exec.LookPath(c); c != "" && err == nil {
			return p
		}
	}
	die("no Chrome/Chromium binary found in PATH")
	return ""
}

func waitJS(ctx context.Context, timeout time.Duration, step, expr string) {
	_, err := chromedp.Run(ctx, chromedp.Poll[bool](expr, chromedp.WithPollingTimeout(timeout), chromedp.WithPollingInterval(200*time.Millisecond)))
	check(step, err)
}

func maybeCapture(ctx context.Context, dir, name string) {
	if dir == "" {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	buf, err := chromedp.Run(ctx, chromedp.CaptureScreenshot())
	if err == nil && len(buf) > 0 {
		_ = os.WriteFile(filepath.Join(dir, name+".png"), buf, 0o644)
	}
}

func newBrowser(ctx context.Context, chromeBin string, w, h int) (context.Context, func()) {
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromeBin),
		chromedp.NoSandbox,
		chromedp.DisableGPU,
		chromedp.WindowSize(w, h),
	)...)
	bctx, cancelBrowser := chromedp.NewContext(allocCtx)
	return bctx, func() { cancelBrowser(); cancelAlloc() }
}

func apiCall(method, url, token, body string) (int, map[string]any, error) {
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	return resp.StatusCode, doc, nil
}

func main() {
	if len(os.Args) < 2 {
		die("usage: shared_spaces_driver <owner-create|guest-verify> ...")
	}
	captureDir := strings.TrimSpace(os.Getenv("SHARED_SPACES_CAPTURE_DIR"))
	chromeBin := findChrome()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	switch os.Args[1] {
	case "owner-create":
		if len(os.Args) < 6 {
			die("usage: owner-create <base-url> <token> <repo-url> <env-out>")
		}
		baseURL, token, repoURL, envOut := strings.TrimRight(os.Args[2], "/"), os.Args[3], os.Args[4], os.Args[5]
		bctx, cleanup := newBrowser(ctx, chromeBin, 1440, 900)
		defer cleanup()

		// 1. Sign in via magic hash token and open #/new
		check("navigate login", chromedp.Do(bctx, chromedp.Navigate(baseURL+"/#token="+token)))
		waitJS(bctx, 15*time.Second, "jobs view ready", `Boolean(document.querySelector('[data-testid="jobs-view"]'))`)
		check("open #/new", chromedp.Do(bctx, chromedp.Navigate(baseURL+"/#/new")))
		waitJS(bctx, 10*time.Second, "new workspace form", `Boolean(document.querySelector('[data-testid="mode-interactive"]'))`)

		prompt := "Create a clean, modern, self-contained interactive web app at .glue/app/index.html with <title>Kyoto Trip Votes</title> and <h1>Kyoto Trip Votes</h1>. Style it nicely with a crisp card layout, subtle shadows, and modern typography. Include a button id=\"vote-btn\" (text: Vote for Ramen) and a span id=\"vote-count\" initialized to 0. On page load, fetch('./kv/votes') and if response is ok and has value.count, set #vote-count text to String(d.value.count). When #vote-btn is clicked, compute next = (parseInt(countEl.textContent, 10) || 0) + 1, await fetch('./kv/votes', {method: 'PUT', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({count: next})}), and update #vote-count text to String(next). Finish once .glue/app/index.html is written."
		check("submit interactive workspace", chromedp.Do(bctx,
			chromedp.Click(`[data-testid="mode-interactive"]`),
			chromedp.SetValue(`[data-testid="new-job-repo"]`, repoURL),
			chromedp.SetValue(`[data-testid="new-job-objective"]`, prompt),
			chromedp.Click(`[data-testid="new-job-submit"]`),
		))
		waitJS(bctx, 45*time.Second, "navigated to job detail", `window.location.hash.startsWith("#/jobs/job-")`)
		hash, err := chromedp.Run(bctx, chromedp.Evaluate[string](`window.location.hash`))
		check("read job hash", err)
		jobID := strings.TrimPrefix(hash, "#/jobs/")
		fmt.Printf("owner_job_id=%s\n", jobID)

		// 2. Wait for Gemini in zero-secret AX sandbox to create .glue/app/index.html & render split-screen Live App
		waitJS(bctx, 4*time.Minute, "split-screen live app renders Kyoto Trip Votes", `(() => {
			const split = document.querySelector('[data-testid="workspace-split"]');
			const panel = document.querySelector('[data-testid="live-app-panel"]');
			const frame = document.querySelector('[data-testid="live-app-frame"]');
			const doc = frame?.contentDocument;
			const status = document.querySelector('[data-testid="workspace-status"]')?.textContent || "";
			return Boolean(
				split?.classList.contains("workspace-split-active") &&
				panel && !panel.hidden &&
				doc && doc.getElementById("vote-btn") && doc.getElementById("vote-count") &&
				status === "Ready for your message"
			);
		})()`)
		maybeCapture(bctx, captureDir, "01-owner-split-screen")

		// 3. Click vote button inside Live App iframe -> verify KV persistence & HttpOnly cookie isolation
		waitJS(bctx, 20*time.Second, "click vote inside live app iframe", `(() => {
			const doc = document.querySelector('[data-testid="live-app-frame"]')?.contentDocument;
			if (!doc) return false;
			if (!window.__voted) { window.__voted = true; doc.getElementById("vote-btn")?.click(); }
			const txt = (doc.getElementById("vote-count")?.textContent || "").trim();
			return txt.includes("1") && !doc.cookie.includes("glue_session");
		})()`)
		maybeCapture(bctx, captureDir, "02-owner-live-app-voted")

		// 4. Open Share drawer in owner browser for screenshot capture
		check("open share drawer", chromedp.Do(bctx, chromedp.Click(`[data-testid="share-btn"]`)))
		waitJS(bctx, 10*time.Second, "share drawer visible", `!document.querySelector('[data-testid="share-drawer"]')?.hidden`)
		maybeCapture(bctx, captureDir, "03-owner-share-drawer")

		// Close SSE cleanly so idle suspend can trigger!
		check("disconnect sse", chromedp.Do(bctx, chromedp.Navigate("about:blank")))
		check("write env", os.WriteFile(envOut, []byte("JOB_ID="+jobID+"\n"), 0o600))

	case "guest-verify":
		if len(os.Args) < 8 {
			die("usage: guest-verify <participant-share-url> <app-only-share-url> <base-url> <owner-token> <job-id> <part-share-id>")
		}
		partURL, appOnlyURL, baseURL, ownerTok, jobID, partShareID := os.Args[2], os.Args[3], strings.TrimRight(os.Args[4], "/"), os.Args[5], os.Args[6], os.Args[7]
		bctx, cleanup := newBrowser(ctx, chromeBin, 1440, 900)
		defer cleanup()

		// 1. Incognito guest joins via participant /s/<token> (zero login!) -> triggers serverless wakeup!
		t0 := time.Now()
		check("guest join participant", chromedp.Do(bctx, chromedp.Navigate(partURL)))
		waitJS(bctx, 90*time.Second, "guest participant lands & wakes live app with persisted vote", `(() => {
			const badge = document.querySelector('[data-testid="guest-role-badge"]');
			const doc = document.querySelector('[data-testid="live-app-frame"]')?.contentDocument;
			const countTxt = (doc?.getElementById("vote-count")?.textContent || "").trim();
			return Boolean(
				badge?.textContent === "Viewing as Participant (shared)" &&
				!document.querySelector('[data-testid="share-btn"]') &&
				!document.querySelector('[data-testid="back-to-jobs"]') &&
				document.querySelector('[data-testid="cancel-job-btn"]')?.hidden &&
				document.querySelector('[data-testid="promote-goal-btn"]')?.hidden &&
				doc && countTxt.includes("1")
			);
		})()`)
		fmt.Printf("guest_wakeup_and_kv_ms=%d\n", time.Since(t0).Milliseconds())
		maybeCapture(bctx, captureDir, "04-guest-participant-woken")

		// 2. Guest sends a follow-up chat message -> Agent updates Live App + repo notes -> auto-reloads!
		check("guest sends tweak", chromedp.Do(bctx,
			chromedp.SetValue(`[data-testid="steer-input"]`, `Add a subtitle badge <p id="shared-tag">Shared Live on AX</p> directly below the <h1> in .glue/app/index.html, and write "Shared Live on AX" to KYOTO_NOTES.md.`),
			chromedp.Click(`[data-testid="steer-submit"]`),
		))
		waitJS(bctx, 3*time.Minute, "guest tweak reflected in live app", `(() => {
			const doc = document.querySelector('[data-testid="live-app-frame"]')?.contentDocument;
			const status = document.querySelector('[data-testid="workspace-status"]')?.textContent || "";
			return Boolean(doc?.body?.textContent?.includes("Shared Live on AX") && status === "Ready for your message");
		})()`)
		maybeCapture(bctx, captureDir, "05-guest-live-app-edited")

		// 3. Test App-Only guest view in a second clean incognito browser!
		appCtx, cleanupApp := newBrowser(ctx, chromeBin, 1280, 860)
		defer cleanupApp()
		check("guest join app-only", chromedp.Do(appCtx, chromedp.Navigate(appOnlyURL)))
		waitJS(appCtx, 30*time.Second, "app-only direct app renders", `Boolean(document.body?.textContent?.includes("Shared Live on AX"))`)
		// Also verify /#/jobs/<id> renders clean App-Only shell with zero code chrome.
		check("guest app-only shell", chromedp.Do(appCtx, chromedp.Navigate(baseURL+"/#/jobs/"+jobID)))
		waitJS(appCtx, 30*time.Second, "app-only webui shell renders", `Boolean(document.querySelector('[data-testid="app-only-view"]') && !document.querySelector('[data-testid="job-diff"]') && !document.querySelector('[data-testid="share-btn"]'))`)
		maybeCapture(appCtx, captureDir, "06-guest-app-only-view")

		// 4. Owner revokes participant share -> guest immediately gets 401 -> login-view!
		st, _, err := apiCall(http.MethodDelete, baseURL+"/v1/jobs/"+jobID+"/shares/"+partShareID, ownerTok, "")
		check("owner revoke share", err)
		if st != http.StatusOK {
			die("revoke share status = %d", st)
		}
		check("guest reload after revoke", chromedp.Do(bctx, chromedp.Reload()))
		waitJS(bctx, 20*time.Second, "revoked guest locked out to login view", `Boolean(document.querySelector('[data-testid="login-view"]'))`)
		maybeCapture(bctx, captureDir, "07-guest-revoked-401")

	default:
		die("unknown mode %q", os.Args[1])
	}
}
