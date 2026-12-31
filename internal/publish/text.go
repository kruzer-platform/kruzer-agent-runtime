package publish

import (
	"regexp"
	"strings"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/visible"
)

const maxTitle = 72

// inTitle takes out of a line what GitHub would act on, in a commit or in a pull request: "[skip ci]"
// and the like, mentions, and issues that a merge would close. A space takes the place of each one:
// without it, what is around could become another.
var inTitle = strings.NewReplacer("[", "(", "]", ")", "@", " ", "#", " ", "://", " ")

// issuePattern is the other way to name an issue.
var issuePattern = regexp.MustCompile(`(?i)\b(gh)-(\d)`)

// inBody takes out the same of a longer text, which stays easy to read. A block of code is enough in
// a pull request, but a repo can make its body the message of the commit in main.
var inBody = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`(?i)\[(skip ci|ci skip|no ci|skip actions|actions skip)\]`), "($1)"},
	{regexp.MustCompile(`(?i)\b(skip-checks):`), "$1"},
	{regexp.MustCompile(`#(\d)`), "# $1"},
	{regexp.MustCompile(`(?i)/(issues|pull)/(\d)`), "/$1/ $2"},
	{issuePattern, "$1 $2"},
}

// title is the first line of the summary, which is untrusted.
func title(summary string) string {
	for line := range strings.Lines(summary) {
		line = strings.Join(strings.Fields(issuePattern.ReplaceAllString(inTitle.Replace(string(visible.Text([]byte(line)))), "$1 $2")), " ")
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > maxTitle {
			line = string(r[:maxTitle-1]) + "…"
		}
		return line
	}
	return "Changes of an agent"
}

// body is the text of the pull request. What people and the agent wrote goes as plain text: no
// mention, link, image or HTML in it counts.
func body(run runs.Run, summary string) string {
	return "Opened by the agent `" + run.Agent + "` of Kruzer, in the run `" + run.ID + "`. A model wrote this change and its summary.\n\n" +
		"### Request\n\n" + fenced(run.Request) + "\n### Summary\n\n" + fenced(summary)
}

// fenced puts a text in a block of code that nothing in the text can close.
func fenced(text string) string {
	text = string(visible.Text([]byte(text)))
	for _, r := range inBody {
		text = r.pattern.ReplaceAllString(text, r.with)
	}
	longest, run := 2, 0
	for _, r := range text {
		if r != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	fence := strings.Repeat("`", longest+1)
	return fence + "text\n" + strings.TrimSpace(text) + "\n" + fence + "\n"
}
