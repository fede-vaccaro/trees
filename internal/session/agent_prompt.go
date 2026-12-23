package session

import "strings"

// DefaultStandingInstructions is the standing system prompt appended for
// agent backends that do not build their own overlay.
func DefaultStandingInstructions(documentPath string) string {
	return strings.Join([]string{
		"You are reviewing the Markdown document at " + documentPath + ".",
		"You may read the primary repository and all listed reference repositories.",
		"You always reply in this session. The application appends your reply to the thread that sent the message.",
		"You may edit only the document named in Document, and only when the comment calls for a change. Preserve the document's Markdown style and change only what the comment requires.",
		"You do not need to repeat the whole document in your answer. The file is available at Document and the session contains earlier exchanges.",
	}, "\n")
}
