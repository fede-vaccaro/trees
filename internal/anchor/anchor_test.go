package anchor

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"mdreview/internal/doc"
)

func TestDiffAndMapRanges(t *testing.T) {
	old := []byte("alpha beta gamma delta\n")
	newSrc := []byte("alpha inserted beta gamma delta\n")
	hunks := Diff(old, newSrc)
	if len(hunks) == 0 {
		t.Fatal("no hunks for insertion")
	}
	// Quote "beta gamma" moves right by len("inserted ").
	qStart := bytes.Index(old, []byte("beta gamma"))
	qEnd := qStart + len("beta gamma")
	ns, ne, overlapped, ok := MapRangeThroughHunks(qStart, qEnd, hunks)
	if !ok || overlapped {
		t.Fatalf("moved range overlapped=%v ok=%v hunks=%+v", overlapped, ok, hunks)
	}
	if string(newSrc[ns:ne]) != "beta gamma" {
		t.Errorf("moved range = %q (%d..%d), want beta gamma", newSrc[ns:ne], ns, ne)
	}

	// Insertion before the quote at its exact start boundary should not be
	// absorbed into the quote.
	old2 := []byte("hello world")
	new2 := []byte("hello big world")
	h2 := Diff(old2, new2)
	s, e := bytes.Index(old2, []byte("world")), len(old2)
	ns, ne, _, ok = MapRangeThroughHunks(s, e, h2)
	if !ok || string(new2[ns:ne]) != "world" {
		t.Errorf("boundary insertion mapped to %q (%d..%d) hunks=%+v", new2[ns:ne], ns, ne, h2)
	}

	// Rewrite overlapping the range: follows the changed range.
	old3 := []byte("The id is the key.\n")
	new3 := []byte("The token is the key.\n")
	h3 := Diff(old3, new3)
	s = bytes.Index(old3, []byte("id"))
	e = s + len("id")
	ns, ne, overlapped, ok = MapRangeThroughHunks(s, e, h3)
	if !ok || !overlapped {
		t.Fatalf("rewrite: overlapped=%v ok=%v hunks=%+v", overlapped, ok, h3)
	}
	if got := string(new3[ns:ne]); !strings.Contains(got, "token") {
		t.Errorf("rewrite mapped to %q", got)
	}

	// Deletion of the range: not ok.
	old4 := []byte("keep remove keep\n")
	new4 := []byte("keep  keep\n")
	h4 := Diff(old4, new4)
	s = bytes.Index(old4, []byte("remove"))
	e = s + len("remove")
	ns, ne, _, ok = MapRangeThroughHunks(s, e, h4)
	if ok {
		t.Errorf("deleted range reported ok %d..%d %q", ns, ne, new4)
	}

	// Deletion before range shifts it.
	old5 := []byte("remove keep me\n")
	new5 := []byte("keep me\n")
	h5 := Diff(old5, new5)
	s = bytes.Index(old5, []byte("keep me"))
	e = len(old5) - 1
	ns, ne, overlapped, ok = MapRangeThroughHunks(s, e, h5)
	if !ok || overlapped || string(new5[ns:ne]) != "keep me" {
		t.Errorf("shift after deletion: %q (%d..%d) overlapped=%v ok=%v hunks=%+v", new5[ns:ne], ns, ne, overlapped, ok, h5)
	}
}

func TestAnchorCRUDAndResolution(t *testing.T) {
	base := []byte("# Doc\n\n## Usage\n\nTo store the user in the database, the id is the first letter of the name from the user credentials.\n\n## Other\n\nNothing here.\n")
	rev1 := "r1"
	quote := "the id is the first letter of the name"
	start := bytes.Index(base, []byte(quote))
	end := start + len(quote)
	a, err := Create(base, start, end, rev1)
	if err != nil {
		t.Fatal(err)
	}
	if a.Quote != quote || a.HeadingPath[len(a.HeadingPath)-1] != "Usage" || a.Unanchored {
		t.Fatalf("created anchor = %+v", a)
	}

	t.Run("insertion before quote", func(t *testing.T) {
		next := []byte(strings.Replace(string(base), "To store", "Please, to store", 1))
		// Also add a paragraph in between to shift block indexes.
		next = bytes.Replace(next, []byte("## Other\n"), []byte("An inserted paragraph.\n\n## Other\n"), 1)
		na, ok := Resolve(a, next, "r2")
		if !ok || na.Unanchored || na.Quote != quote {
			t.Fatalf("resolve = %+v ok=%v", na, ok)
		}
		if got := string(next[na.Start:na.End]); got != quote {
			t.Errorf("anchored text = %q", got)
		}
		if na.Revision != "r2" {
			t.Errorf("revision = %q", na.Revision)
		}
	})

	t.Run("exact quote in same section disambiguates duplicate", func(t *testing.T) {
		dup := []byte("# Doc\n\n## Usage\n\n" + quote + ".\n\n## Other\n\n" + quote + ".\n")
		na, ok := Resolve(a, dup, "r2")
		if !ok {
			t.Fatal("did not resolve")
		}
		if na.HeadingPath[len(na.HeadingPath)-1] != "Usage" {
			t.Errorf("attached to %v, want Usage", na.HeadingPath)
		}
		if na.Start != bytes.Index(dup, []byte(quote)) {
			t.Errorf("wrong occurrence at %d", na.Start)
		}
	})

	t.Run("moved section", func(t *testing.T) {
		moved := []byte("# Doc\n\n## Other\n\nNothing here.\n\n## Usage\n\nTo store the user in the database, " + quote + " from the user credentials.\n")
		na, ok := Resolve(a, moved, "r2")
		if !ok || na.Quote != quote {
			t.Fatalf("moved resolve = %+v ok=%v", na, ok)
		}
		if got := string(moved[na.Start:na.End]); got != quote {
			t.Errorf("moved text = %q", got)
		}
		if na.HeadingPath[len(na.HeadingPath)-1] != "Usage" {
			t.Errorf("heading path = %v", na.HeadingPath)
		}
	})

	t.Run("ambiguous duplicate in same section parked", func(t *testing.T) {
		amb := []byte("# Doc\n\n## Usage\n\nX, " + quote + ".\n\nY, " + quote + ".\n")
		na, ok := Resolve(a, amb, "r2")
		if ok || !na.Unanchored {
			t.Fatalf("expected unanchored, got %+v ok=%v", na, ok)
		}
		if na.Quote != quote {
			t.Errorf("unanchored quote changed: %q", na.Quote)
		}
	})

	t.Run("deleted parked", func(t *testing.T) {
		del := []byte("# Doc\n\n## Usage\n\nNothing.\n")
		na, ok := Resolve(a, del, "r2")
		if ok || !na.Unanchored || na.Quote != quote {
			t.Fatalf("deleted resolve = %+v ok=%v", na, ok)
		}
	})

	t.Run("whitespace normalised fuzzy", func(t *testing.T) {
		rewritten := []byte("# Doc\n\n## Usage\n\nTo store the user in the database, the id  is the first letter of the name from the user credentials.\n")
		na, ok := Resolve(a, rewritten, "r2")
		if !ok || na.Quote == "" {
			t.Fatalf("whitespace resolve failed: %+v ok=%v", na, ok)
		}
		if !strings.Contains(na.Quote, "first letter") {
			t.Errorf("resolved quote = %q", na.Quote)
		}
	})

	t.Run("minor rewrite fuzzy", func(t *testing.T) {
		rewritten := []byte("# Doc\n\n## Usage\n\nTo store the user in the database, the id is the first character of the name from the user credentials.\n")
		na, ok := Resolve(a, rewritten, "r2")
		if !ok {
			t.Fatalf("fuzzy rewrite failed; unanchored=%v", na.Unanchored)
		}
		if !strings.Contains(na.Quote, "first character") {
			t.Errorf("resolved quote = %q", na.Quote)
		}
	})

	t.Run("edit through follows rewritten target", func(t *testing.T) {
		oldSrc := []byte("# Doc\n\n## Usage\n\nKeep this sentence. The id is the first letter of the name. Done.\n")
		oldQuote := "The id is the first letter of the name"
		os := bytes.Index(oldSrc, []byte(oldQuote))
		oa, err := Create(oldSrc, os, os+len(oldQuote), "r1")
		if err != nil {
			t.Fatal(err)
		}
		newSrc := []byte("# Doc\n\n## Usage\n\nKeep this sentence. The identifier is user.name. Done.\n")
		hunks := Diff(oldSrc, newSrc)
		na, ok := ResolveEditThrough(oa, newSrc, "r2", hunks)
		if !ok || na.Unanchored {
			t.Fatalf("edit-through failed: %+v ok=%v hunks=%+v", na, ok, hunks)
		}
		if !strings.Contains(na.Quote, "identifier") {
			t.Errorf("edit-through quote = %q", na.Quote)
		}
		if strings.Contains(na.Quote, "Keep this sentence") || strings.Contains(na.Quote, "Done.") {
			t.Errorf("edit-through range too wide: %q", na.Quote)
		}
	})

	t.Run("edit through unchanged moves", func(t *testing.T) {
		oldSrc := []byte("# Doc\n\nKeep this. The target words here. Later.\n")
		q := "The target words here"
		os := bytes.Index(oldSrc, []byte(q))
		oa, _ := Create(oldSrc, os, os+len(q), "r1")
		newSrc := []byte("# Doc\n\nInserted before.\n\nKeep this. The target words here. Later.\n")
		hunks := Diff(oldSrc, newSrc)
		na, ok := ResolveEditThrough(oa, newSrc, "r2", hunks)
		if !ok || na.Quote != q {
			t.Fatalf("edit-through unchanged = %+v ok=%v hunks=%+v", na, ok, hunks)
		}
	})

	t.Run("selection crossing blocks normalized", func(t *testing.T) {
		src := []byte("First paragraph.\n\nSecond paragraph.\n")
		p1 := bytes.Index(src, []byte("paragraph."))
		p2 := bytes.Index(src, []byte("Second"))
		a2, err := Create(src, p1, p2+3, "r1")
		if err != nil {
			t.Fatal(err)
		}
		// Block range of first paragraph runs through the end of the second.
		sm := doc.Analyze(src)
		if a2.Start != sm.Blocks[0].SrcStart || a2.End != sm.Blocks[1].SrcEnd {
			t.Errorf("normalized = %d..%d, want %d..%d (%q)", a2.Start, a2.End, sm.Blocks[0].SrcStart, sm.Blocks[1].SrcEnd, a2.Quote)
		}
	})
}

func TestLargeDocumentAnchorResolution(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Big\n\n")
	for i := 0; i < 3000; i++ {
		b.WriteString("Filler paragraph with ordinary words and some numbers ")
		b.WriteString(strings.Repeat("abc ", 10))
		b.WriteString(".\n\n")
	}
	quote := "the important unicorn passage lives here"
	start := b.Len()
	b.WriteString("Before " + quote + " after.\n\n")
	for i := 0; i < 3000; i++ {
		b.WriteString("More filler text after the target to make it large ")
		b.WriteString(strings.Repeat("def ", 10))
		b.WriteString(".\n\n")
	}
	src := []byte(b.String())
	a, err := Create(src, start+len("Before "), start+len("Before ")+len(quote), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if a.Quote != quote {
		t.Fatalf("quote = %q", a.Quote)
	}
	// Insert text earlier and resolve exactly.
	edited := append([]byte("Inserted intro.\n\n"), src...)
	t0 := time.Now()
	na, ok := Resolve(a, edited, "r2")
	if !ok || na.Quote != quote {
		t.Fatalf("large exact resolve = %+v ok=%v", na, ok)
	}
	if got := string(edited[na.Start:na.End]); got != quote {
		t.Errorf("resolved text = %q", got)
	}
	// Minor rewrite resolves fuzzily without scanning forever.
	rewritten := bytes.Replace(edited, []byte("unicorn passage"), []byte("unicorn passageway"), 1)
	na, ok = Resolve(a, rewritten, "r3")
	if !ok || !strings.Contains(na.Quote, "passageway") {
		t.Fatalf("large fuzzy resolve = %+v ok=%v", na, ok)
	}
	if elapsed := time.Since(t0); elapsed > 10*time.Second {
		t.Errorf("large anchor resolution took %v", elapsed)
	}
}
