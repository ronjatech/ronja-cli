package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/spf13/cobra"
)

// `ronja docs` is a read verb outside "sync verbs yes, resource verbs no": it
// names no resource and asks Ronja's own documentation, which is the same for
// every organization. It is a thin caller of GET /api/v2/docs/search and
// /docs/page; --json prints the server's answer undecoded.

func newDocsCmd() *cobra.Command {
	var page string
	var offset int

	cmd := &cobra.Command{
		Use:   "docs <question>",
		Short: "Ask Ronja's documentation how to do something, in your own words",
		Long: `Ask Ronja's documentation how to do something, in your own words.

  ronja docs run a workflow every night
  ronja docs --page /docs/api/guides/automations.md
  ronja docs --page /docs/api/guides/automations.md --offset 65536

Searches the customer docs, the API guides and the built-in skill pages, and
prints at most 5 whole passages nearest the question, each with its source,
page and heading, then the API requests your credential may send that match
it. The passages are the nearest ones, not a guaranteed answer. The words
after docs are the question, so quotes are optional; at most 500 characters.

--page reads a whole page by the id a passage shows, in parts of at most
64 KiB; a longer page says which --offset reads on.

--json prints the server's answer as it is (GET /api/v2/docs/search, or
GET /api/v2/docs/page with --page).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			question := strings.TrimSpace(strings.Join(args, " "))
			page = strings.TrimSpace(page)
			switch {
			case page != "" && question != "":
				return errors.New("give a question or --page, not both")
			case page == "" && cmd.Flags().Changed("offset"):
				return errors.New("--offset reads part of a page, so it needs --page <id>")
			case page == "" && question == "":
				return errors.New("ask a question: ronja docs <question>, or read a page with --page <id>")
			}
			resolved, err := resolveInstance()
			if err != nil {
				return err
			}
			client := newClient(resolved.URL, resolved.Token)

			if page != "" {
				raw, err := client.ReadDocsPage(cmd.Context(), page, offset)
				if err != nil {
					return docsCallError(err)
				}
				if flagJSON {
					return emitJSON(raw)
				}
				var part api.DocsPagePart
				if err := json.Unmarshal(raw, &part); err != nil {
					return fmt.Errorf("read the page: %w", err)
				}
				printDocsPage(os.Stdout, part)
				return nil
			}

			raw, err := client.SearchDocs(cmd.Context(), question)
			if err != nil {
				return docsCallError(err)
			}
			if flagJSON {
				return emitJSON(raw)
			}
			var answer api.DocsAnswer
			if err := json.Unmarshal(raw, &answer); err != nil {
				return fmt.Errorf("read the answer: %w", err)
			}
			printDocsAnswer(os.Stdout, answer)
			return nil
		},
	}
	cmd.Flags().StringVar(&page, "page", "", "read this page whole, by the id a passage shows")
	cmd.Flags().IntVar(&offset, "offset", 0, "with --page: where to read on, the offset a part names")
	return cmd
}

// docsCallError names a 404 for what it is: only an instance without the docs
// routes answers one (an unknown page is a 400).
func docsCallError(err error) error {
	if api.StatusOf(err) == http.StatusNotFound {
		return errors.New("this Ronja instance has no documentation search yet (HTTP 404); read its API index with: ronja api /llms.txt")
	}
	return err
}

func printDocsAnswer(w io.Writer, a api.DocsAnswer) {
	if c := strings.TrimSpace(a.SkillCaveat); c != "" {
		fmt.Fprintf(w, "%s\n\n", c)
	}
	for i, p := range a.Passages {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "%s · %s\n%s\n\n", p.Source, docsHeadingPath(p), p.Page)
		fmt.Fprintln(w, strings.TrimSpace(p.Text))
	}
	if strings.TrimSpace(a.Endpoints) != "" {
		if len(a.Passages) > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "API requests your credential may send (with ronja api):\n%s\n", strings.TrimSpace(a.Endpoints))
	}
	fmt.Fprintf(w, "\nRanked by %s · docs of release %s\n", a.Ranking, a.Release)
	for _, n := range a.Notes {
		fmt.Fprintln(w, n)
	}
	if len(a.Passages) > 0 {
		fmt.Fprintf(w, "Read a whole page: ronja docs --page %s\n", a.Passages[0].Page)
	}
}

// docsHeadingPath is the page title and the passage's heading path, without
// the heading's first step when that is the title again.
func docsHeadingPath(p api.DocsPassage) string {
	parts := []string{p.Title}
	for i, h := range strings.Split(p.Heading, " > ") {
		if h = strings.TrimSpace(h); h != "" && !(i == 0 && h == p.Title) {
			parts = append(parts, h)
		}
	}
	return strings.Join(parts, " › ")
}

func printDocsPage(w io.Writer, part api.DocsPagePart) {
	fmt.Fprint(w, part.Content)
	if !strings.HasSuffix(part.Content, "\n") {
		fmt.Fprintln(w)
	}
	if part.NextOffset != 0 {
		fmt.Fprintf(w, "\nThe page goes on: ronja docs --page %s --offset %d\n", part.Page, part.NextOffset)
	}
}
