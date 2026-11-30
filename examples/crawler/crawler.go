// Package crawler is the day 18 experiment: a concurrent crawler with
// bounded parallelism, built on context and golang.org/x/sync/errgroup.
// Not part of the gateway. Run: go test -v -race ./examples/crawler
//
// The crawl goes level by level (breadth first). For each level one
// coordinating goroutine starts a fetch per new URL through an errgroup
// whose SetLimit caps how many run at once. Only the coordinator calls
// g.Go and only the coordinator touches the "seen" set, so neither needs a
// lock. See docs/notes.md, day 18, for why calling g.Go from inside the
// fetch goroutines would deadlock.
package crawler

import (
	"context"
	"fmt"

	"golang.org/x/sync/errgroup"
)

// Fetcher returns the links found on the page at url.
type Fetcher interface {
	Fetch(ctx context.Context, url string) (links []string, err error)
}

// Page is the outcome of fetching one URL.
type Page struct {
	URL   string
	Depth int // 0 for the root
	Links []string
	Err   error // a failed page doesn't stop the crawl
}

// Options control a crawl.
type Options struct {
	MaxDepth int // 0 = the root only
	Limit    int // fetches in flight at once; <= 0 means 1
}

// Crawl fetches root and the pages it links to, up to opts.MaxDepth levels
// deep, each URL at most once. Pages come back in breadth-first order.
//
// A page that fails to fetch is recorded in Page.Err and the crawl goes on.
// Only cancellation stops it early: Crawl then returns the pages fetched so
// far together with ctx's error.
func Crawl(ctx context.Context, f Fetcher, root string, opts Options) ([]Page, error) {
	limit := max(opts.Limit, 1)
	seen := map[string]bool{root: true}
	level := []string{root}
	var pages []Page

	for depth := 0; depth <= opts.MaxDepth && len(level) > 0; depth++ {
		results, err := fetchLevel(ctx, f, level, depth, limit)
		pages = append(pages, results...)
		if err != nil {
			return pages, err
		}

		var next []string
		for _, p := range results {
			for _, link := range p.Links {
				if !seen[link] {
					seen[link] = true
					next = append(next, link)
				}
			}
		}
		level = next
	}
	return pages, nil
}

// fetchLevel fetches urls with at most limit fetches in flight and returns
// one Page per URL, in the order of urls.
func fetchLevel(ctx context.Context, f Fetcher, urls []string, depth, limit int) ([]Page, error) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(limit)

	// Each goroutine writes only its own slot (same trick as fetchall), so
	// the slice needs no lock; g.Wait orders the writes before the reads.
	pages := make([]Page, len(urls))
	for i, url := range urls {
		// g.Go blocks while limit fetches are running: this loop is the
		// back-pressure. Stop handing out work as soon as ctx is done.
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			links, err := f.Fetch(gctx, url)
			pages[i] = Page{URL: url, Depth: depth, Links: links, Err: err}
			// Returning an error would cancel gctx for the whole level.
			// Page errors are data; only cancellation is fatal.
			if err != nil && gctx.Err() != nil {
				return gctx.Err()
			}
			return nil
		})
	}
	err := g.Wait()

	// Drop the slots of URLs that were never started.
	done := pages[:0]
	for _, p := range pages {
		if p.URL != "" {
			done = append(done, p)
		}
	}
	if err == nil {
		err = ctx.Err() // the loop may have stopped early without any fetch failing
	}
	if err != nil {
		return done, fmt.Errorf("crawl stopped at depth %d: %w", depth, err)
	}
	return done, nil
}
