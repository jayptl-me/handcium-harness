// `handcium models refresh` reads each site's own model menu through the browser
// and writes the dated cache the picker serves.
// It never opens T3 and never touches a thread: one tab per site, read,
// close.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/models"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/tabdriver"
)

var refreshSiteOrder = []string{"chatgpt", "claude", "gemini", "mistral"}

type refreshResult struct {
	Site       string   `json:"site"`
	Rows       int      `json:"rows"`
	Complete   bool     `json:"complete"`
	New        []string `json:"new,omitempty"`
	Error      string   `json:"error,omitempty"`
	CloseError string   `json:"closeError,omitempty"`
}

func runModels(args []string) int {
	if len(args) == 0 || args[0] != "refresh" {
		fmt.Fprintln(os.Stderr, "usage: handcium models refresh [--json]")
		return 2
	}
	asJSON := false
	for _, a := range args[1:] {
		switch a {
		case "--json":
			asJSON = true
		default:
			fmt.Fprintf(os.Stderr, "unknown argument %q\nusage: handcium models refresh [--json]\n", a)
			return 2
		}
	}

	cache := models.LoadCache()
	if cache.Sites == nil {
		cache.Sites = map[string]models.SiteCache{}
	}
	cache.Version = 1
	results := make([]refreshResult, 0, len(refreshSiteOrder))
	read := 0
	for _, site := range refreshSiteOrder {
		desc, err := sites.Get(site)
		if err != nil {
			results = append(results, refreshResult{Site: site, Error: err.Error()})
			continue
		}
		tab, err := tabdriver.Claim(desc.Home, false)
		if err != nil {
			results = append(results, refreshResult{Site: site, Error: err.Error()})
			continue
		}
		// Show the tab before reading: a tab the browser parks in the
		// background does not render its picker (the same wake the turn
		// flow does after Open). Closing it right after keeps the user's
		// browser as it was, apart from the second it takes to read.
		_, _ = tabdriver.Call("activate_tab", map[string]any{"agent": tab.Owner, "tabId": tab.ID, "requireOwner": true})
		models.AwaitComposer(tab, desc.Composer, models.PickerWait)
		entries, complete, err := models.RefreshSite(tab, site)
		// Close only this tab. Release is the pre-owner legacy path and
		// closes every tab the bridge ever opened, which includes a live
		// agent turn's tab; close_tab names one id and refuses any tab
		// this process did not claim.
		closeErr := tab.Close()
		if err != nil {
			results = append(results, refreshResult{Site: site, Error: err.Error()})
			continue
		}
		known := map[string]bool{}
		for _, v := range models.StaticValues(site) {
			known[v] = true
		}
		fresh := []string{}
		for _, e := range entries {
			if !known[e.Value] {
				fresh = append(fresh, e.Value)
			}
		}
		cache.Sites[site] = models.SiteCache{
			MenuAt:   time.Now().UTC().Format(time.RFC3339),
			Complete: complete,
			Entries:  models.CacheEntries(entries),
		}
		res := refreshResult{Site: site, Rows: len(entries), Complete: complete, New: fresh}
		if closeErr != nil {
			res.CloseError = closeErr.Error()
		}
		results = append(results, res)
		read++
	}

	var saveErr error
	if read > 0 {
		cache.RefreshedAt = time.Now().UTC().Format(time.RFC3339)
		saveErr = models.SaveCache(cache)
	}

	if asJSON {
		doc := map[string]any{
			"sites":     results,
			"cachePath": models.CachePath(),
			"read":      read,
			"written":   saveErr == nil && read > 0,
		}
		if saveErr != nil {
			doc["saveError"] = saveErr.Error()
		}
		data, _ := json.MarshalIndent(doc, "", " ")
		fmt.Println(string(data))
	} else {
		fmt.Printf("HANDCIUM model refresh %s\n", time.Now().UTC().Format(time.RFC3339))
		for _, r := range results {
			if r.Error != "" {
				fmt.Printf("%-8s  FAILED: %s\n", r.Site, r.Error)
				continue
			}
			state := "complete"
			if !r.Complete {
				state = "partial (built-in list fills gaps)"
			}
			line := fmt.Sprintf("%-8s %2d rows  %s", r.Site, r.Rows, state)
			if len(r.New) > 0 {
				line += "  new: " + strings.Join(r.New, ", ")
			}
			if r.CloseError != "" {
				line += "  (tab close failed: " + r.CloseError + ")"
			}
			fmt.Println(line)
		}
		switch {
		case read == 0:
			fmt.Println("cache: not written (no site was read)")
		case saveErr != nil:
			fmt.Printf("cache: %s NOT written: %v\n", models.CachePath(), saveErr)
		default:
			fmt.Printf("cache: %s\n", models.CachePath())
		}
	}

	if saveErr != nil || read == 0 {
		return 1
	}
	return 0
}
