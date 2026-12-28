package redfish

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// Root is the Redfish service root.
const Root = "/redfish/v1"

// Limits bound one crawl.
type Limits struct {
	MaxResources int  // resources requested at most (DefaultMaxResources)
	AllLogs      bool // also the members of log-entry and signature collections, and their next pages
}

// Resource is one path's outcome.
type Resource struct {
	Path      string
	Status    int // HTTP status; 0 = no answer
	Body      json.RawMessage
	Truncated bool
	Err       string
}

// Crawl is the walk of one BMC's tree, in the order it was read.
type Crawl struct {
	Resources []*Resource
	byPath    map[string]*Resource
	Requests  int
	Unvisited int    // linked paths left unread when a budget ran out
	Budget    string // which budget ran out: "resources" or "time"
	Duration  time.Duration
}

// Get returns the resource read at path, or nil.
func (c *Crawl) Get(path string) *Resource { return c.byPath[cleanPath(path)] }

// getter is what a crawl needs of a client (a fake in tests).
type getter interface {
	Get(ctx context.Context, path string) Response
}

// Walk reads the tree from the service root, breadth first, one request at
// a time, until every linked path is read or a budget runs out (ctx's
// deadline, lim.MaxResources).
func Walk(ctx context.Context, g getter, lim Limits) *Crawl {
	max := lim.MaxResources
	if max <= 0 {
		max = DefaultMaxResources
	}
	start := time.Now()
	c := &Crawl{byPath: map[string]*Resource{}}
	queued := map[string]bool{Root: true}
	queue := []string{Root}
	for len(queue) > 0 {
		if ctx.Err() != nil {
			c.Budget = "time"
			break
		}
		if len(c.Resources) >= max {
			c.Budget = "resources"
			break
		}
		p := queue[0]
		queue = queue[1:]
		r := &Resource{Path: p}
		resp := g.Get(ctx, p)
		c.Requests++
		if (resp.Status == 503 || resp.Status == 429) && resp.RetryAfter > 0 && ctx.Err() == nil {
			wait := min(resp.RetryAfter, maxRetryAfter)
			select {
			case <-time.After(wait):
			case <-ctx.Done():
			}
			if ctx.Err() == nil {
				resp = g.Get(ctx, p)
				c.Requests++
			}
		}
		r.Status, r.Truncated = resp.Status, resp.Truncated
		if resp.Err != nil {
			r.Err = resp.Err.Error()
		}
		if len(resp.Body) > 0 && json.Valid(resp.Body) {
			r.Body = json.RawMessage(resp.Body)
		} else if len(resp.Body) > 0 && r.Err == "" && resp.Status == 200 {
			r.Err = "the body is not JSON"
		}
		c.Resources = append(c.Resources, r)
		c.byPath[p] = r
		if resp.Status != 200 || r.Body == nil {
			continue
		}
		for _, l := range links(r.Body) {
			l = cleanLink(l)
			if l == "" || queued[l] || !follow(l, lim) {
				continue
			}
			queued[l] = true
			queue = append(queue, l)
		}
		// A nextLink is the BMC's own string, query and all: it is held to the
		// same rules as a link (follow), and a query may only page.
		if next := nextLink(r.Body); next != "" && !queued[next] && follow(next, lim) && pagingOnly(next) && (lim.AllLogs || !isBulk(p)) {
			queued[next] = true
			queue = append(queue, next)
		}
	}
	c.Unvisited = len(queue)
	c.Duration = time.Since(start)
	return c
}

// follow reports whether a linked path is read. Action targets are never
// requested (they are POST endpoints); the schema and message registries are
// documentation, not inventory; a log's entries are read only with AllLogs
// (the collection page, with its count, always is).
func follow(p string, lim Limits) bool {
	lp := strings.ToLower(p)
	switch {
	case strings.Contains(lp, "/actions/") || strings.HasSuffix(lp, "/actions"):
		return false
	case !strings.HasPrefix(p, Root+"/") && p != Root:
		return false
	case strings.Contains(p, "/Actions/") || strings.HasSuffix(p, "/Actions"):
		return false
	case strings.HasPrefix(p, Root+"/JsonSchemas"), strings.HasPrefix(p, Root+"/Registries"),
		strings.HasPrefix(p, Root+"/$metadata"), strings.HasPrefix(p, Root+"/odata"):
		return false
	case !lim.AllLogs && (strings.Contains(p, "/Entries/") || strings.Contains(p, "/Signatures/")):
		return false
	}
	return true
}

// isBulk reports whether a collection's members are records rather than
// parts: log entries and secure-boot signature hashes (a dbx holds hundreds).
// Its page, with the count, is read; its members and next pages only with
// AllLogs.
// pagingOnly reports whether a link's query only pages ($skip, $top): a
// BMC-supplied $expand or $filter is not followed.
func pagingOnly(p string) bool {
	_, q, ok := strings.Cut(p, "?")
	if !ok {
		return true
	}
	for _, kv := range strings.Split(q, "&") {
		k, _, _ := strings.Cut(kv, "=")
		if k != "$skip" && k != "$top" && k != "%24skip" && k != "%24top" {
			return false
		}
	}
	return true
}

func isBulk(p string) bool {
	p, _, _ = strings.Cut(p, "?")
	return strings.HasSuffix(p, "/Entries") || strings.HasSuffix(p, "/Signatures")
}

// cleanLink reduces an @odata.id to a path: no fragment (a JSON pointer into
// the resource), no trailing slash. An absolute URL is refused: links are
// followed on the BMC that served them only.
func cleanLink(l string) string {
	if strings.Contains(l, "://") {
		return ""
	}
	l, _, _ = strings.Cut(l, "#")
	return cleanPath(l)
}

func cleanPath(p string) string {
	base, q, hasQ := strings.Cut(p, "?")
	for len(base) > 1 && strings.HasSuffix(base, "/") {
		base = strings.TrimSuffix(base, "/")
	}
	if hasQ {
		return base + "?" + q
	}
	return base
}

// links collects every @odata.id in a resource. A query is dropped: only a
// nextLink (nextLink) carries one that matters.
func links(body json.RawMessage) []string {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				if s, ok := x.(string); ok && k == "@odata.id" {
					s, _, _ = strings.Cut(s, "?")
					out = append(out, s)
					continue
				}
				walk(x)
			}
		case []any:
			for _, x := range t {
				walk(x)
			}
		}
	}
	walk(v)
	sort.Strings(out) // map order is random; the crawl's order is not
	return out
}

func nextLink(body json.RawMessage) string {
	var v struct {
		Next string `json:"Members@odata.nextLink"`
	}
	if json.Unmarshal(body, &v) != nil || v.Next == "" || strings.Contains(v.Next, "://") {
		return ""
	}
	if v.Next != Root && !strings.HasPrefix(v.Next, Root+"/") {
		return ""
	}
	return cleanPath(v.Next)
}
