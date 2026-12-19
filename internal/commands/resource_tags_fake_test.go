package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/taglist"
)

type fakeTagRoute struct {
	mu sync.Mutex
	// catalog is the organization's tags by id; on each target's ids, by
	// "<kind>/<id>".
	catalog map[string]string
	on      map[string][]string
	next    int
	// calls counts every request to the route; patches the PATCHes.
	calls, patches int
	// failPatch answers every PATCH with this status (0: serve it).
	failPatch int
}

// routeHook is a fake instance's way to put a route in front of its handler
// once its server has started.
type routeHook struct {
	mu    sync.Mutex
	route func(w http.ResponseWriter, r *http.Request) bool
}

func (h *routeHook) wrap(inner http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		route := h.route
		h.mu.Unlock()
		if route == nil || !route(w, r) {
			inner(w, r)
		}
	})
}

// installTagRoute puts the tag route in front of a fake instance's handler.
func installTagRoute(hook *routeHook) *fakeTagRoute {
	route := &fakeTagRoute{catalog: map[string]string{}, on: map[string][]string{}}
	hook.mu.Lock()
	defer hook.mu.Unlock()
	hook.route = func(w http.ResponseWriter, r *http.Request) bool {
		target, ok := strings.CutPrefix(r.URL.Path, "/api/v2/tag/of/")
		if ok {
			route.serve(w, r, target)
		}
		return ok
	}
	return route
}

// ensure reuses a name case-insensitively, or mints it. Caller holds mu.
func (r *fakeTagRoute) ensure(name string) string {
	for id, have := range r.catalog {
		if strings.EqualFold(have, strings.TrimSpace(name)) {
			return id
		}
	}
	r.next++
	id := fmt.Sprintf("tag-%d", r.next)
	r.catalog[id] = strings.TrimSpace(name)
	return id
}

func (r *fakeTagRoute) list(target string) []api.Tag {
	out := []api.Tag{}
	for _, id := range r.on[target] {
		out = append(out, api.Tag{ID: id, Name: r.catalog[id]})
	}
	return out
}

// tagInWebApp and untagInWebApp are a colleague in the web app.
func (r *fakeTagRoute) tagInWebApp(target, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id := r.ensure(name); !slices.Contains(r.on[target], id) {
		r.on[target] = append(r.on[target], id)
	}
}

func (r *fakeTagRoute) untagInWebApp(target, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on[target] = slices.DeleteFunc(r.on[target], func(id string) bool { return strings.EqualFold(r.catalog[id], name) })
}

func (r *fakeTagRoute) rename(from, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, name := range r.catalog {
		if name == from {
			r.catalog[id] = to
		}
	}
}

// names is a target's tag names, sorted and joined.
func (r *fakeTagRoute) names(target string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, tag := range r.list(target) {
		out = append(out, tag.Name)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func (r *fakeTagRoute) counts() (calls, patches int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.patches
}

func (r *fakeTagRoute) serve(w http.ResponseWriter, req *http.Request, target string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if req.Method == http.MethodGet {
		writeJSON(w, r.list(target))
		return
	}
	r.patches++
	if r.failPatch != 0 {
		http.Error(w, `{"error":"forbidden"}`, r.failPatch)
		return
	}
	var in api.PatchTagsInput
	if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	for _, name := range in.Add {
		if strings.HasPrefix(strings.TrimSpace(name), "tag-") {
			http.Error(w, fmt.Sprintf(`{"error":"tag name %q has the shape of a resource id, so nothing could tell the two apart — pick a name of a different shape"}`, name), http.StatusBadRequest)
			return
		}
	}
	current := slices.DeleteFunc(slices.Clone(r.on[target]), func(id string) bool { return slices.Contains(in.RemoveIDs, id) })
	var added, removed []string
	for _, id := range in.RemoveIDs {
		if slices.Contains(r.on[target], id) {
			removed = append(removed, r.catalog[id])
		}
	}
	final := len(current)
	for _, name := range in.Add {
		if !slices.ContainsFunc(current, func(id string) bool { return strings.EqualFold(r.catalog[id], name) }) {
			final++
		}
	}
	if final > taglist.MaxTags {
		http.Error(w, `{"error":"at most 20 tags per resource","code":"tag_limit"}`, http.StatusBadRequest)
		return
	}
	for _, name := range in.Add {
		if id := r.ensure(name); !slices.Contains(current, id) {
			current = append(current, id)
			added = append(added, r.catalog[id])
		}
	}
	r.on[target] = current
	writeJSON(w, map[string]any{"tags": r.list(target), "added": added, "removed": removed,
		"unmatchedRemoves": []string{}, "created": []string{}})
}
