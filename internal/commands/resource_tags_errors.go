package commands

import (
	"fmt"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/taglist"
)

// tagsDriftedReason is a push's or status's words for plan.Drifted, naming
// both ways to settle it.
func tagsDriftedReason(names []string, noun string) string {
	n := len(names)
	return fmt.Sprintf("%s %s removed from the %s in Ronja since the last push, or the %s deleted, so a push leaves %s off — delete %s from the file, or run `ronja sync pull` to take the removal in",
		tagNames(names), agree(n, "was", "were"), noun, agree(n, "tag was", "tags were"),
		agree(n, "it", "them"), agree(n, "it", "them"))
}

// overTagLimit is the stop the push makes itself, from the tags it has just
// read: the server's cap is on the final set, which holds what colleagues
// added too. Nothing is sent, and the next push asks again.
func overTagLimit(file taggedFile, current []api.Tag, plan tagPlan) string {
	final := len(current) - len(plan.RemoveIDs) + len(plan.Adds)
	if final <= taglist.MaxTags {
		return ""
	}
	return fmt.Sprintf("over the %d-tag limit: the %s would hold %d tags after adding %s — remove some in the web app or from the file",
		taglist.MaxTags, file.Noun, final, tagNames(plan.Adds))
}

// tagErrorReason words a failed read or write. The handler's role and
// visibility gates both answer a bare 403, and GET and PATCH share the
// visibility gate, so a 403 on "read" is visibility and on "write" the role.
func tagErrorReason(err error, verb, noun string) string {
	status, code := api.StatusOf(err), api.WireCodeOf(err)
	switch {
	case status == 400 && code == api.TagLimitCode:
		return fmt.Sprintf("the server refused the %s's tags: %v", noun, err)
	case status == 400 && code == api.TagOverlapCode:
		return fmt.Sprintf("a tag was renamed in the web app while this push reconciled the %s's tags (%v) — push again", noun, err)
	case status == 403 && (code == api.InsufficientScopeCode || scopeDenied(err)):
		return fmt.Sprintf("this token's scope doesn't allow %s on tags — use a token with data:write", scopeDeniedAction(err, verb))
	case status == 403 && verb == "read":
		return fmt.Sprintf("you can't see this %s, so its tags can't be read or changed", noun)
	case status == 403:
		return "your role can't change tags — it takes the user role or above"
	case status == 404 || status == 405:
		return olderServerTagReason
	default:
		return fmt.Sprintf("the %s's tags could not be reconciled: %v", noun, err)
	}
}

// scopeDeniedAction echoes the action a scope 403 names (`token scope "data"
// does not permit write`), or fallback when the message names none.
func scopeDeniedAction(err error, fallback string) string {
	if _, action, ok := strings.Cut(api.CodeOf(err), " does not permit "); ok && strings.TrimSpace(action) != "" {
		return strings.TrimSpace(action)
	}
	return fallback
}

// tagsNotAppliedError is a push whose problems were ONLY in tag halves (and
// possibly health checks). Typed like checksNotAppliedError so `sync apply`
// publishes past it: undrafted tags must not hold a deploy hostage. Still an
// error: the command exits non-zero.
type tagsNotAppliedError struct {
	msg      string
	problems []string
	cause    error
	checks   *checksNotAppliedError
}

func (e *tagsNotAppliedError) Error() string { return e.msg }
func (e *tagsNotAppliedError) Unwrap() error { return e.cause }

// fileTags is one file's tag outcome, as newTagsNotApplied reads it.
type fileTags struct {
	Path string
	Tags *tagResult
}

func newTagsNotApplied(msg string, files []fileTags, checks *checksNotAppliedError) *tagsNotAppliedError {
	out := &tagsNotAppliedError{msg: msg, checks: checks}
	for _, file := range files {
		if !file.Tags.failed() {
			continue
		}
		if out.cause == nil {
			out.cause = file.Tags.cause
		}
		out.problems = append(out.problems, fmt.Sprintf("%s tags not applied (%s)", file.Path, file.Tags.Reason))
	}
	return out
}

// tagsNotAppliedIn is the error a push returns when the resources' own writes
// landed and only tags did not; nil when every list applied.
func tagsNotAppliedIn(files []fileTags) error {
	err := newTagsNotApplied("", files, nil)
	if len(err.problems) == 0 {
		return nil
	}
	err.msg = fmt.Sprintf("the tags of %d file(s) did not apply: %s", len(err.problems), strings.Join(err.problems, "; "))
	return err
}

// tagsNotAppliedAfter takes checksErr from checksNotAppliedAfter: nil, or a
// *checksNotAppliedError whose message already names the published tables.
func tagsNotAppliedAfter(detail string, published []string, tags *tagsNotAppliedError, checksErr error) error {
	if tags == nil {
		return checksErr
	}
	out := &tagsNotAppliedError{problems: tags.problems, cause: tags.cause}
	if checksErr != nil {
		if c, ok := checksErr.(*checksNotAppliedError); ok {
			out.checks = c
			if out.cause == nil {
				out.cause = c.cause
			}
		}
		out.msg = fmt.Sprintf("%s; and the tags of %d file(s) did not apply: %s", checksErr.Error(), len(tags.problems), strings.Join(tags.problems, "; "))
		return out
	}
	if len(published) > 0 {
		detail += " (" + strings.Join(published, ", ") + ")"
	}
	out.msg = fmt.Sprintf("%s, but the tags of %d file(s) did not apply: %s", detail, len(tags.problems), strings.Join(tags.problems, "; "))
	return out
}
