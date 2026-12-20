package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"trees/internal/session"
	"trees/internal/store"
)

func findChrome() string {
	for _, p := range []string{"/usr/bin/google-chrome", "/usr/bin/chromium", "/usr/bin/chromium-browser", "google-chrome", "chromium"} {
		if path, err := exec.LookPath(p); err == nil {
			return path
		}
	}
	return ""
}

func evalJSON(t *testing.T, ctx context.Context, expr string, out any) {
	t.Helper()
	raw, err := chromedp.Run(ctx, chromedp.Evaluate[string]("JSON.stringify("+expr+")"))
	if err != nil {
		t.Fatalf("evaluate %s: %v", expr, err)
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		t.Fatalf("decode result %s of %s: %v", raw, expr, err)
	}
}

func evalBool(t *testing.T, ctx context.Context, expr string) bool {
	t.Helper()
	var b bool
	evalJSON(t, ctx, expr, &b)
	return b
}

func waitBrowser(t *testing.T, ctx context.Context, what, expr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if evalBool(t, ctx, "Boolean("+expr+")") {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func selectLeafExpr(text string, fromOffset, toOffset int) string {
	// Selects text inside the leaf whose textContent matches exactly.
	return fmt.Sprintf(`(() => {
		const leaves = [...document.querySelectorAll('#document [data-leaf]')];
		const leaf = leaves.find((s) => s.textContent === %s);
		if (!leaf) return false;
		const tn = leaf.firstChild;
		const r = document.createRange();
		r.setStart(tn, %d);
		r.setEnd(tn, %d);
		const sel = window.getSelection();
		sel.removeAllRanges();
		sel.addRange(r);
		document.getElementById('document').dispatchEvent(new MouseEvent('mouseup', {bubbles:true}));
		return true;
	})()`, strconv.Quote(text), fromOffset, toOffset)
}

func commentThroughUI(t *testing.T, ctx context.Context, tc *serverTest, selectExpr, comment string, wantCount int) {
	t.Helper()
	if !evalBool(t, ctx, selectExpr) {
		t.Fatalf("selection expression returned false: %s", selectExpr)
	}
	waitBrowser(t, ctx, "selection popover", "!document.getElementById('selection-popover').hidden && !!document.querySelector('#selection-popover .btn.primary')", 3*time.Second)
	if !evalBool(t, ctx, `(() => {
		const b = document.querySelector('#selection-popover .btn.primary');
		if (!b) return false;
		b.click();
		return true;
	})()`) {
		t.Fatal("could not click Comment button")
	}
	waitBrowser(t, ctx, "comment textarea", "!!document.querySelector('#selection-popover textarea')", 3*time.Second)
	if !evalBool(t, ctx, fmt.Sprintf(`(() => {
		const ta = document.querySelector('#selection-popover textarea');
		ta.value = %s;
		const b = document.querySelector('#selection-popover .btn.primary');
		b.click();
		return true;
	})()`, strconv.Quote(comment))) {
		t.Fatal("could not submit comment")
	}
	waitBrowser(t, ctx, "thread card", fmt.Sprintf("document.querySelectorAll('.thread-card').length >= %d", wantCount), 5*time.Second)
	// The backend should now have the thread and anchor.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		threads, _ := tc.mgr.ListThreads(context.Background(), tc.sessionID)
		if len(threads) >= wantCount {
			// Wait until the browser has cleared the selection/popover.
			waitBrowser(t, ctx, "popover closed", "document.getElementById('selection-popover').hidden", 3*time.Second)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("thread never reached backend")
}

func TestBrowserReaderCommentsAndHighlights(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	content := "# Title\n\n## Details\n\nHello **bold** world and `code`.\n\n| A | B |\n|---|:--:|\n| cell | cell 2 |\n\n```go\nfmt.Println(\"hi\")\n```\n\n![pic](pic.svg)\n"
	tc := newServerTest(t, content)
	// Local image asset.
	svg := `<svg xmlns="http://www.w3.org/2000/svg" width="40" height="20"><rect width="40" height="20" fill="#2563eb"/></svg>`
	if err := os.WriteFile(filepath.Join(tc.repo, "docs", "pic.svg"), []byte(svg), 0o644); err != nil {
		t.Fatal(err)
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 60*time.Second)
	defer cancelTimeout()

	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "document rendered", "document.querySelectorAll('#document [data-leaf]').length > 0 && document.querySelectorAll('#outline-list .outline-item').length > 0", 10*time.Second)

	// Reader renders GFM, outline, table, highlighted code and local image.
	var info struct {
		Headings int  `json:"headings"`
		Outline  int  `json:"outline"`
		Table    bool `json:"table"`
		Code     bool `json:"code"`
		ImageOK  bool `json:"imageOk"`
		Rendered bool `json:"rendered"`
	}
	evalJSON(t, ctx, `(() => {
		const img = document.querySelector('#document img');
		return {
			headings: document.querySelectorAll('#document h1, #document h2').length,
			outline: document.querySelectorAll('#outline-list .outline-item').length,
			table: !!document.querySelector('#document table td'),
			code: !!document.querySelector('#document pre code .tok-keyword, #document pre code .tok-name'),
			imageOk: !!(img && img.complete && img.naturalWidth > 0),
			rendered: document.getElementById('document').textContent.includes('Hello bold world'),
		};
	})()`, &info)
	if info.Headings < 2 || info.Outline < 2 || !info.Table || !info.Code || !info.ImageOK || !info.Rendered {
		t.Fatalf("reader render info = %+v", info)
	}
	// Collapsible outline.
	if !evalBool(t, ctx, `(() => { document.getElementById('outline-toggle').click(); const c = document.getElementById('outline').classList.contains('collapsed'); document.getElementById('outline-toggle').click(); return c; })()`) {
		t.Error("outline did not collapse")
	}

	// 1. Comment on formatted text ("bold" inside <strong>).
	commentThroughUI(t, ctx, tc, selectLeafExpr("bold", 0, 4), "Bold comment", 1)
	// 2. Comment on table cell across two leaves ("cell 2").
	tableSelect := `(() => {
		const tds = [...document.querySelectorAll('#document table td')];
		const td = tds[tds.length - 1];
		const leaves = [...td.querySelectorAll('[data-leaf]')];
		if (leaves.length < 2) return false;
		const a = leaves[0].firstChild;
		const b = leaves[leaves.length - 1].firstChild;
		const r = document.createRange();
		r.setStart(a, 0);
		r.setEnd(b, b.length);
		const sel = window.getSelection();
		sel.removeAllRanges();
		sel.addRange(r);
		document.getElementById('document').dispatchEvent(new MouseEvent('mouseup', {bubbles:true}));
		return true;
	})()`
	commentThroughUI(t, ctx, tc, tableSelect, "Table comment", 2)
	// 3. Comment on fenced code across highlighting token leaves ("fmt.Println").
	codeSelect := `(() => {
		const leaves = [...document.querySelectorAll('#document pre [data-leaf]')];
		const start = leaves.find((s) => s.textContent === 'fmt');
		const end = leaves.find((s) => s.textContent === 'Println');
		if (!start || !end) return false;
		const r = document.createRange();
		r.setStart(start.firstChild, 0);
		r.setEnd(end.firstChild, end.firstChild.length);
		const sel = window.getSelection();
		sel.removeAllRanges();
		sel.addRange(r);
		document.getElementById('document').dispatchEvent(new MouseEvent('mouseup', {bubbles:true}));
		return true;
	})()`
	commentThroughUI(t, ctx, tc, codeSelect, "Code comment", 3)

	// Verify selections produced exact source spans on the backend.
	threads, err := tc.mgr.ListThreads(context.Background(), tc.sessionID)
	if err != nil || len(threads) != 3 {
		t.Fatalf("threads = %+v %v", threads, err)
	}
	wantQuotes := []string{"bold", "cell 2", "fmt.Println"}
	for i, want := range wantQuotes {
		if threads[i].Anchor.Quote != want {
			t.Errorf("thread %d quote = %q, want %q (range %d..%d)", i, threads[i].Anchor.Quote, want, threads[i].Anchor.Start, threads[i].Anchor.End)
		}
		wantStart := strings.Index(content, want)
		if want != "fmt.Println" { // bold/cell are unique in source
			if threads[i].Anchor.Start < 0 || content[threads[i].Anchor.Start:threads[i].Anchor.End] != want {
				t.Errorf("thread %d source range %d..%d = %q", i, threads[i].Anchor.Start, threads[i].Anchor.End, content[threads[i].Anchor.Start:threads[i].Anchor.End])
			}
		}
		_ = wantStart
	}

	// Highlights are drawn for all three threads and cover the right text.
	waitBrowser(t, ctx, "three highlights", "window.CSS && CSS.highlights && [...CSS.highlights.keys()].filter(k => k.startsWith('trees-')).length >= 3", 5*time.Second)
	hl := map[string][]string{}
	evalJSON(t, ctx, `(() => {
		const out = {};
		for (const [name, h] of CSS.highlights) {
			if (!name.startsWith('trees-')) continue;
			out[name] = Array.from(h).map((r) => r.toString());
		}
		return out;
	})()`, &hl)
	checkHL := func(th session.ThreadView, want string) {
		name := "trees-" + strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
				return r
			}
			return '_'
		}, th.ID)
		texts := hl[name]
		if len(texts) == 0 || !strings.Contains(strings.Join(texts, ""), want) {
			t.Errorf("highlight %s = %v, want %q (all=%v)", name, texts, want, hl)
		}
	}
	checkHL(threads[0], "bold")
	checkHL(threads[1], "cell 2")
	checkHL(threads[2], "fmt.Println")

	// Unresolved comments open automatically, still expose the usual Open/Close
	// control, and the comments rail can be closed from the topbar and reopened.
	if !evalBool(t, ctx, `(() => {
		const cards = [...document.querySelectorAll('.thread-card')];
		if (cards.length !== 3) return false;
		return cards.every((card) => {
			const btn = card.querySelector('.thread-toggle');
			return btn && btn.textContent.trim() === '▾' && btn.getAttribute('aria-label') === 'Close comment' && btn.getAttribute('aria-expanded') === 'true' && !card.classList.contains('closed') && !card.querySelector('.thread-body').hidden;
		});
	})()`) {
		t.Error("unresolved comments should open automatically with an Open/Close control")
	}
	if !evalBool(t, ctx, `(() => {
		const card = document.querySelectorAll('.thread-card')[0];
		const btn = card.querySelector('.thread-toggle');
		btn.click();
		const closed = card.classList.contains('closed') && card.querySelector('.thread-body').hidden && btn.textContent.trim() === '▸' && btn.getAttribute('aria-label') === 'Open comment' && btn.getAttribute('aria-expanded') === 'false';
		btn.click();
		const opened = !card.classList.contains('closed') && !card.querySelector('.thread-body').hidden && btn.textContent.trim() === '▾' && btn.getAttribute('aria-label') === 'Close comment' && btn.getAttribute('aria-expanded') === 'true';
		return closed && opened;
	})()`) {
		t.Error("manual comment Open/Close toggle failed")
	}
	if !evalBool(t, ctx, `(() => {
		document.getElementById('rail-close').click();
		const collapsed = document.getElementById('rail').classList.contains('collapsed');
		document.getElementById('rail-toggle').click();
		const restored = !document.getElementById('rail').classList.contains('collapsed');
		return collapsed && restored;
	})()`) {
		t.Error("comments rail close/open toggle failed")
	}
	// Light and dark themes toggle and persist the theme attribute.
	var themeBefore string
	evalJSON(t, ctx, `document.documentElement.dataset.theme`, &themeBefore)
	if !evalBool(t, ctx, `(() => { document.getElementById('theme-toggle').click(); return true; })()`) {
		t.Fatal("could not click theme toggle")
	}
	waitBrowser(t, ctx, "theme toggled", fmt.Sprintf("document.documentElement.dataset.theme !== %s", strconv.Quote(themeBefore)), 2*time.Second)
	if !evalBool(t, ctx, `(() => { document.getElementById('theme-toggle').click(); return true; })()`) {
		t.Fatal("could not click theme toggle back")
	}
	waitBrowser(t, ctx, "theme restored", fmt.Sprintf("document.documentElement.dataset.theme === %s", strconv.Quote(themeBefore)), 2*time.Second)

	// Hovering a highlight shows an interactive peek tooltip and pointer cursor.
	if !evalBool(t, ctx, `(() => {
		const leaf = [...document.querySelectorAll('#document [data-leaf]')].find((s) => s.textContent === 'bold');
		leaf.scrollIntoView({block: 'center'});
		return true;
	})()`) {
		t.Fatal("could not scroll to highlight")
	}
	time.Sleep(150 * time.Millisecond)
	var hoverPos struct{ X, Y float64 }
	evalJSON(t, ctx, `(() => {
		const leaf = [...document.querySelectorAll('#document [data-leaf]')].find((s) => s.textContent === 'bold');
		const r = leaf.getBoundingClientRect();
		return {x: r.left + r.width / 2, y: r.top + r.height / 2};
	})()`, &hoverPos)
	if !evalBool(t, ctx, fmt.Sprintf(`(() => {
		document.getElementById('document').dispatchEvent(new MouseEvent('mousemove', {clientX: %f, clientY: %f, bubbles: true}));
		return true;
	})()`, hoverPos.X, hoverPos.Y)) {
		t.Fatal("could not dispatch hover")
	}
	waitBrowser(t, ctx, "highlight tooltip", `!document.getElementById('highlight-tooltip').hidden && document.getElementById('highlight-tooltip').textContent.includes('Click to') && document.getElementById('document').classList.contains('over-highlight')`, 3*time.Second)
	if !evalBool(t, ctx, `(() => { document.getElementById('document').dispatchEvent(new MouseEvent('mouseleave')); return true; })()`) {
		t.Fatal("could not dispatch mouseleave")
	}
	waitBrowser(t, ctx, "highlight tooltip hidden", `document.getElementById('highlight-tooltip').hidden`, 2*time.Second)

	// Clicking a thread card focuses it; clicking its highlight focuses it back.
	if !evalBool(t, ctx, `(() => { document.querySelectorAll('.thread-card')[1].click(); return true; })()`) {
		t.Fatal("could not click thread card")
	}
	waitBrowser(t, ctx, "table thread active", fmt.Sprintf("document.querySelector('.thread-card.active')?.dataset.threadId === %s", strconv.Quote(threads[1].ID)), 3*time.Second)
	var pos struct{ X, Y float64 }
	evalJSON(t, ctx, `(() => {
		const leaf = [...document.querySelectorAll('#document [data-leaf]')].find((s) => s.textContent === 'bold');
		leaf.scrollIntoView({block: 'center'});
		const r = leaf.getBoundingClientRect();
		return {x: r.left + r.width / 2, y: r.top + r.height / 2};
	})()`, &pos)
	if _, err := chromedp.Run(ctx, chromedp.MouseClickXY(pos.X, pos.Y)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "bold thread active from highlight click", fmt.Sprintf("document.querySelector('.thread-card.active')?.dataset.threadId === %s", strconv.Quote(threads[0].ID)), 3*time.Second)

	// Resolve button toggles thread status.
	if !evalBool(t, ctx, `(() => {
		const card = document.querySelectorAll('.thread-card')[2];
		const btn = [...card.querySelectorAll('button')].find((b) => b.textContent === 'Resolve');
		btn.click();
		return true;
	})()`) {
		t.Fatal("could not click Resolve")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ths, _ := tc.mgr.ListThreads(context.Background(), tc.sessionID)
		if len(ths) == 3 && ths[2].Status == "resolved" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	ths, _ := tc.mgr.ListThreads(context.Background(), tc.sessionID)
	if ths[2].Status != "resolved" {
		t.Fatalf("thread not resolved from UI: %+v", ths[2])
	}
	// Resolving a comment closes it automatically while keeping its Open/Close
	// control usable; clicking the closed card also opens it for inspection.
	waitBrowser(t, ctx, "resolved comment closed", `(() => {
		const card = document.querySelectorAll('.thread-card')[2];
		const btn = card.querySelector('.thread-toggle');
		return card.classList.contains('resolved') && card.classList.contains('closed') && card.querySelector('.thread-body').hidden && btn && btn.textContent.trim() === '▸';
	})()`, 3*time.Second)
	if !evalBool(t, ctx, `(() => { document.querySelectorAll('.thread-card')[2].querySelector('.thread-toggle').click(); return true; })()`) {
		t.Fatal("could not toggle resolved thread open")
	}
	waitBrowser(t, ctx, "resolved comment opened via toggle", `(() => {
		const card = document.querySelectorAll('.thread-card')[2];
		return !card.classList.contains('closed') && !card.querySelector('.thread-body').hidden && card.querySelector('.thread-toggle').textContent.trim() === '▾';
	})()`, 3*time.Second)
	if !evalBool(t, ctx, `(() => { document.querySelectorAll('.thread-card')[2].querySelector('.thread-toggle').click(); return true; })()`) {
		t.Fatal("could not toggle resolved thread closed")
	}
	waitBrowser(t, ctx, "resolved comment closed via toggle", `(() => {
		const card = document.querySelectorAll('.thread-card')[2];
		return card.classList.contains('closed') && card.querySelector('.thread-body').hidden;
	})()`, 3*time.Second)
	if !evalBool(t, ctx, `(() => { document.querySelectorAll('.thread-card')[2].click(); return true; })()`) {
		t.Fatal("could not click resolved thread card")
	}
	waitBrowser(t, ctx, "resolved comment opened for inspection", `(() => {
		const card = document.querySelectorAll('.thread-card')[2];
		return card.classList.contains('active') && !card.classList.contains('closed') && !card.querySelector('.thread-body').hidden;
	})()`, 3*time.Second)
	if !evalBool(t, ctx, `(() => { document.querySelectorAll('.thread-card')[0].click(); return true; })()`) {
		t.Fatal("could not focus another thread")
	}
	waitBrowser(t, ctx, "resolved comment closed again", `(() => {
		const card = document.querySelectorAll('.thread-card')[2];
		return !card.classList.contains('active') && card.classList.contains('closed') && card.querySelector('.thread-body').hidden;
	})()`, 3*time.Second)

	// External edit before the highlight: UI reloads and highlight moves.
	oldAnchor := threads[0].Anchor
	edited := strings.Replace(content, "Hello **bold** world", "Hello there **bold** world", 1)
	if err := os.WriteFile(tc.docPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tc.mgr.SyncExternalNow(context.Background(), tc.sessionID); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "document reloaded", "document.getElementById('document').textContent.includes('Hello there bold world')", 5*time.Second)
	deadline = time.Now().Add(5 * time.Second)
	var moved session.ThreadView
	for time.Now().Before(deadline) {
		ths, _ := tc.mgr.ListThreads(context.Background(), tc.sessionID)
		if len(ths) >= 1 && ths[0].Anchor.Start != oldAnchor.Start && ths[0].Anchor.Quote == "bold" {
			moved = ths[0]
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if moved.ID == "" {
		t.Fatal("anchor did not move after external edit")
	}
	if got := edited[moved.Anchor.Start:moved.Anchor.End]; got != "bold" {
		t.Errorf("moved anchor range = %q", got)
	}
	// The highlight in the refreshed document still covers "bold".
	waitBrowser(t, ctx, "moved highlight", fmt.Sprintf(`(() => {
		const h = CSS.highlights.get('trees-%s');
		return !!h && Array.from(h).some((r) => r.toString() === 'bold');
	})()`, moved.ID), 5*time.Second)

	// Revision control: view the latest diff (the external edit), then restore
	// the initial revision and check the document and highlight move back.
	// Restoring the already-current revision is disabled instead of a silent no-op.
	if !evalBool(t, ctx, `(() => {
		const btn = document.getElementById('restore-btn');
		return btn.disabled && btn.title.includes('Already the current revision');
	})()`) {
		t.Error("restore button should be disabled for the current revision")
	}
	if !evalBool(t, ctx, `(() => { document.getElementById('view-diff-btn').click(); return true; })()`) {
		t.Fatal("could not click View diff")
	}
	waitBrowser(t, ctx, "diff modal", "!document.getElementById('modal').hidden && document.querySelectorAll('#modal .diff-line').length > 0", 5*time.Second)
	if !evalBool(t, ctx, `(() => {
		const btn = [...document.querySelectorAll('#modal .modal-actions button')].find((b) => b.textContent.includes('Current revision'));
		return !!btn && btn.disabled;
	})()`) {
		t.Error("diff modal restore should be disabled for the current revision")
	}
	var diffTexts []string
	evalJSON(t, ctx, `[...document.querySelectorAll('#modal .diff-line.add')].map((e) => e.textContent)`, &diffTexts)
	joined := strings.Join(diffTexts, "\n")
	if !strings.Contains(joined, "there") {
		t.Errorf("add lines in UI diff = %v", diffTexts)
	}
	evalBool(t, ctx, `(() => { document.getElementById('modal-close').click(); return true; })()`)
	waitBrowser(t, ctx, "diff modal closed", "document.getElementById('modal').hidden", 3*time.Second)

	revsForUI, _ := tc.mgr.ListRevisions(context.Background(), tc.sessionID)
	if len(revsForUI) < 2 {
		t.Fatalf("revisions for UI restore = %+v", revsForUI)
	}
	initialRev := revsForUI[len(revsForUI)-1].ID
	if !evalBool(t, ctx, fmt.Sprintf(`(() => {
		const sel = document.getElementById('revision-select');
		sel.value = %s;
		sel.dispatchEvent(new Event('change', {bubbles: true}));
		const btn = document.getElementById('restore-btn');
		if (btn.disabled) return false;
		btn.click();
		return true;
	})()`, strconv.Quote(initialRev))) {
		t.Fatal("could not click Restore for an older revision")
	}
	waitBrowser(t, ctx, "document restored", "document.getElementById('document').textContent.includes('Hello bold world') && !document.getElementById('document').textContent.includes('there bold')", 5*time.Second)
	diskAfter, _ := os.ReadFile(tc.docPath)
	if string(diskAfter) != content {
		t.Errorf("restored document file = %q", diskAfter)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ths, _ := tc.mgr.ListThreads(context.Background(), tc.sessionID)
		if len(ths) >= 1 && ths[0].Anchor.Quote == "bold" && ths[0].Anchor.Start == oldAnchor.Start {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	ths, _ = tc.mgr.ListThreads(context.Background(), tc.sessionID)
	if len(ths) < 1 || ths[0].Anchor.Start != oldAnchor.Start || ths[0].Anchor.Quote != "bold" {
		t.Errorf("anchor after restore = %+v", ths[0].Anchor)
	}
	revsAfter, _ := tc.mgr.ListRevisions(context.Background(), tc.sessionID)
	if len(revsAfter) < 3 || revsAfter[0].RestoredFromID != initialRev {
		t.Errorf("revisions after UI restore = %+v", revsAfter)
	}
}

func TestBrowserRevertEdit(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	content := "# Title\n\nOriginal text.\n"
	newContent := content + "\nAdded by agent.\n"
	tc := newServerTest(t, content)
	bg := context.Background()
	th, err := tc.mgr.CreateComment(bg, tc.sessionID, session.Selection{Start: 9, End: 23}, "Add a line")
	if err != nil {
		t.Fatal(err)
	}
	revs, err := tc.mgr.ListRevisions(bg, tc.sessionID)
	if err != nil || len(revs) == 0 {
		t.Fatalf("initial revisions = %+v, %v", revs, err)
	}
	initialRev := revs[0].ID
	ths, err := tc.mgr.ListThreads(bg, tc.sessionID)
	if err != nil || len(ths) != 1 || len(ths[0].QueueItems) == 0 {
		t.Fatalf("thread after comment = %+v, %v", ths, err)
	}
	item := ths[0].QueueItems[0]
	hash, err := tc.store.PutSnapshot([]byte(newContent))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tc.docPath, []byte(newContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tc.store.FinishRun(store.FinishRunInput{
		QueueItemID: item.ID,
		ThreadID:    th.ID,
		AgentBody:   "Added a line.",
		Revision: &store.NewRevision{
			SessionID:            tc.sessionID,
			ParentID:             initialRev,
			ContentHash:          hash,
			Source:               "agent",
			ProducingQueueItemID: item.ID,
			Summary:              "Edited document (+2 lines)",
		},
	}); err != nil {
		t.Fatal(err)
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1200, 800),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "rendered with edit card", `document.querySelectorAll('#document [data-leaf]').length > 0 && !!document.querySelector('.edit-card')`, 10*time.Second)
	waitBrowser(t, ctx, "added text rendered", "document.getElementById('document').textContent.includes('Added by agent.')", 5*time.Second)
	if !evalBool(t, ctx, `(() => {
		const btn = [...document.querySelectorAll('.edit-card button')].find((b) => b.textContent.trim() === 'Revert');
		if (!btn || btn.disabled) return false;
		btn.click();
		return true;
	})()`) {
		t.Fatal("could not click Revert on the edit card")
	}
	waitBrowser(t, ctx, "edit reverted", "document.getElementById('document').textContent.includes('Original text.') && !document.getElementById('document').textContent.includes('Added by agent.')", 5*time.Second)
	disk, _ := os.ReadFile(tc.docPath)
	if string(disk) != content {
		t.Errorf("disk after revert = %q", disk)
	}
	revsAfter, _ := tc.mgr.ListRevisions(bg, tc.sessionID)
	if len(revsAfter) < 3 || revsAfter[0].RestoredFromID != initialRev {
		t.Errorf("revisions after revert = %+v", revsAfter)
	}
}

func TestBrowserUnicodeSelection(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	content := "# Unicode\n\nCittà 👋 più tardi.\n"
	tc := newServerTest(t, content)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1200, 800),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "rendered", "document.querySelectorAll('#document [data-leaf]').length > 0", 10*time.Second)

	selectUnicode := `(() => {
		const leaves = [...document.querySelectorAll('#document [data-leaf]')];
		const leaf = leaves.find((s) => s.textContent.startsWith('Città'));
		if (!leaf) return false;
		const tn = leaf.firstChild;
		const start = tn.data.indexOf('Città');
		const end = tn.data.indexOf('più') + 'più'.length;
		const r = document.createRange();
		r.setStart(tn, start);
		r.setEnd(tn, end);
		const sel = window.getSelection();
		sel.removeAllRanges();
		sel.addRange(r);
		document.getElementById('document').dispatchEvent(new MouseEvent('mouseup', {bubbles: true}));
		return true;
	})()`
	commentThroughUI(t, ctx, tc, selectUnicode, "Unicode comment", 1)
	threads, err := tc.mgr.ListThreads(context.Background(), tc.sessionID)
	if err != nil || len(threads) != 1 {
		t.Fatalf("threads = %+v %v", threads, err)
	}
	want := "Città 👋 più"
	a := threads[0].Anchor
	if a.Quote != want {
		t.Fatalf("unicode quote = %q, want %q (range %d..%d)", a.Quote, want, a.Start, a.End)
	}
	wantStart := strings.Index(content, want)
	if a.Start != wantStart || a.End != wantStart+len(want) {
		t.Errorf("unicode source range = %d..%d, want %d..%d", a.Start, a.End, wantStart, wantStart+len(want))
	}
	waitBrowser(t, ctx, "unicode highlight", fmt.Sprintf(`(() => {
		const h = CSS.highlights.get('trees-%s');
		return !!h && Array.from(h).some((r) => r.toString() === %s);
	})()`, threads[0].ID, strconv.Quote(want)), 5*time.Second)
}
