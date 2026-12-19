package wfdir

import "fmt"

// The `tags` record of every file that lists tags, keyed by the file's path
// (empty for a workflow's or data app's ronja.json) and by the row it was taken
// against: a record taken against another row answers nil, by the invariant
// every lock entry states.

// TagsApplied reads what one file's `tags` list last applied to row id.
func (l *Lock) TagsApplied(stack string, kind Kind, path, id string) []AppliedTag {
	if l == nil || stack == "" || id == "" {
		return nil
	}
	entry := l.Stacks[stack]
	var recordedID string
	var applied []AppliedTag
	switch kind.Name {
	case KindWorkflow, KindDataApp:
		recordedID, applied = entry.TagsAppliedTo, entry.tagsOn(kind)
	case KindAutomation:
		a := entry.Automations[path]
		recordedID, applied = a.AutomationID, a.TagsApplied
	case KindAgent:
		a := entry.Agents[path]
		recordedID, applied = a.AgentID, a.TagsApplied
	case KindPipeline:
		if isMetricPath(path) {
			m := entry.Metrics[path]
			recordedID, applied = m.MetricID, m.TagsApplied
		} else {
			d := entry.TableDocs[path]
			recordedID, applied = d.TableID, d.TagsApplied
		}
	default:
		panic(fmt.Sprintf("TagsApplied has no arm for folder kind %q", kind.Name))
	}
	if recordedID != id {
		return nil
	}
	return applied
}

// tagsOn is a workflow's or data app's record when it was taken against the
// row the stack is bound to now.
func (s LockStack) tagsOn(kind Kind) []AppliedTag {
	bound := s.WorkflowID
	if kind.Name == KindDataApp {
		bound = s.DataAppID
	}
	if bound == "" || s.TagsAppliedTo != bound {
		return nil
	}
	return s.TagsApplied
}

// SetTagsApplied records what a tag write left on row id, and nothing else in
// the entry moves. A path recorded against another row is reset first; a
// workflow's or data app's stack bound to another row records nothing. An
// empty stack writes nothing: a folder with no named stack keeps its record in
// the local baseline (InstanceState.SetTagsApplied).
func (l *Lock) SetTagsApplied(stack string, kind Kind, path, id string, applied []AppliedTag) {
	if stack == "" || id == "" {
		return
	}
	applied = append([]AppliedTag(nil), applied...)
	switch kind.Name {
	case KindWorkflow, KindDataApp:
		entry, ok := l.entry(stack)
		if !ok || (kind.Name == KindWorkflow && entry.WorkflowID != id) || (kind.Name == KindDataApp && entry.DataAppID != id) {
			return
		}
		entry.TagsApplied, entry.TagsAppliedTo = applied, id
		l.Stacks[stack] = entry
	case KindAutomation:
		l.editAutomation(stack, path, id, func(a *LockAutomation) { a.TagsApplied = applied })
	case KindAgent:
		entry := l.stack(stack)
		if entry.Agents == nil {
			entry.Agents = map[string]LockAgent{}
		}
		a := entry.Agents[path]
		if a.AgentID != id {
			a = LockAgent{AgentID: id}
		}
		a.TagsApplied = applied
		entry.Agents[path] = a
		l.Stacks[stack] = entry
	case KindPipeline:
		if isMetricPath(path) {
			l.editMetric(stack, path, id, func(m *LockMetric) { m.TagsApplied = applied })
			return
		}
		entry := l.stack(stack)
		if entry.TableDocs == nil {
			entry.TableDocs = map[string]LockTableDocs{}
		}
		d := entry.TableDocs[path]
		if d.TableID != id {
			d = LockTableDocs{TableID: id}
		}
		d.TagsApplied = applied
		entry.TableDocs[path] = d
		l.Stacks[stack] = entry
	default:
		panic(fmt.Sprintf("SetTagsApplied has no arm for folder kind %q", kind.Name))
	}
}

// StateTags is a workflow's or data app's `tags` record in the local baseline
// of a folder with no named stack: LockStack.TagsApplied's legacy half.
type StateTags struct {
	ResourceID string       `json:"resourceID"`
	Applied    []AppliedTag `json:"applied,omitempty"`
}

// TagsApplied is Lock.TagsApplied for a folder with no named stack. A nil
// baseline answers nil: nothing recorded, so the push only adds.
func (i *InstanceState) TagsApplied(kind Kind, path, id string) []AppliedTag {
	if i == nil || id == "" {
		return nil
	}
	switch kind.Name {
	case KindWorkflow, KindDataApp:
		if i.Tags != nil && i.Tags.ResourceID == id {
			return i.Tags.Applied
		}
	case KindPipeline:
		if isMetricPath(path) {
			if m := i.Metrics[path]; m.MetricID == id {
				return m.TagsApplied
			}
		} else if d := i.TableDocs[path]; d.TableID == id {
			return d.TagsApplied
		}
	}
	return nil
}

// SetTagsApplied is Lock.SetTagsApplied for a folder with no named stack. An
// automation folder with no stack keeps no record (see SetAutomationSeen), and
// its push refuses a list.
func (i *InstanceState) SetTagsApplied(kind Kind, path, id string, applied []AppliedTag) {
	if i == nil || id == "" {
		return
	}
	applied = append([]AppliedTag(nil), applied...)
	switch kind.Name {
	case KindWorkflow, KindDataApp:
		i.Tags = &StateTags{ResourceID: id, Applied: applied}
	case KindPipeline:
		if isMetricPath(path) {
			if i.Metrics == nil {
				i.Metrics = map[string]MetricState{}
			}
			m := i.Metrics[path]
			if m.MetricID != id {
				m = MetricState{MetricID: id}
			}
			m.TagsApplied = applied
			i.Metrics[path] = m
			return
		}
		if i.TableDocs == nil {
			i.TableDocs = map[string]TableDocsState{}
		}
		d := i.TableDocs[path]
		if d.TableID != id {
			d = TableDocsState{TableID: id}
		}
		d.TagsApplied = applied
		i.TableDocs[path] = d
	}
}
