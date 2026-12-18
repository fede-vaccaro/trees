package session

import (
	"fmt"
	"strings"
)

// DiffLine is one line in a revision diff shown in the UI.
type DiffLine struct {
	Kind string `json:"kind"` // "equal", "add", "remove"
	Text string `json:"text"`
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.TrimSuffix(l, "\n")
	}
	return out
}

// LineDiff computes a readable line diff between two document versions.
func LineDiff(oldText, newText string) []DiffLine {
	a := splitDiffLines(oldText)
	b := splitDiffLines(newText)
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	out := make([]DiffLine, 0, len(a)+len(b))
	for i := 0; i < pre; i++ {
		out = append(out, DiffLine{Kind: "equal", Text: a[i]})
	}
	am := a[pre : len(a)-suf]
	bm := b[pre : len(b)-suf]
	if len(am)*len(bm) > 4_000_000 {
		for _, l := range am {
			out = append(out, DiffLine{Kind: "remove", Text: l})
		}
		for _, l := range bm {
			out = append(out, DiffLine{Kind: "add", Text: l})
		}
	} else if len(am) > 0 || len(bm) > 0 {
		// Classic LCS.
		n, m := len(am), len(bm)
		dp := make([][]int, n+1)
		for i := range dp {
			dp[i] = make([]int, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if am[i] == bm[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < n && j < m {
			if am[i] == bm[j] {
				out = append(out, DiffLine{Kind: "equal", Text: am[i]})
				i++
				j++
			} else if dp[i+1][j] >= dp[i][j+1] {
				out = append(out, DiffLine{Kind: "remove", Text: am[i]})
				i++
			} else {
				out = append(out, DiffLine{Kind: "add", Text: bm[j]})
				j++
			}
		}
		for ; i < n; i++ {
			out = append(out, DiffLine{Kind: "remove", Text: am[i]})
		}
		for ; j < m; j++ {
			out = append(out, DiffLine{Kind: "add", Text: bm[j]})
		}
	}
	for i := len(a) - suf; i < len(a); i++ {
		out = append(out, DiffLine{Kind: "equal", Text: a[i]})
	}
	return out
}

func diffSummary(oldText, newText string) string {
	adds, removes := 0, 0
	for _, l := range LineDiff(oldText, newText) {
		switch l.Kind {
		case "add":
			adds++
		case "remove":
			removes++
		}
	}
	if adds == 0 && removes == 0 {
		return "Edited document"
	}
	return fmt.Sprintf("Edited document (+%d −%d lines)", adds, removes)
}
