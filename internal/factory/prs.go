package factory

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// PRInfo holds pull request review, check, and merge-queue metadata fetched from GitHub GraphQL.
type PRInfo struct {
	Number             int    `json:"number"`
	Title              string `json:"title"`
	URL                string `json:"url"`
	Draft              bool   `json:"draft"`
	State              string `json:"state"` // open, merged, closed
	ReviewDecision     string `json:"reviewDecision,omitempty"`
	MergeStateStatus   string `json:"mergeStateStatus,omitempty"`
	HeadRefName        string `json:"headRefName,omitempty"`
	InMergeQueue       bool   `json:"inMergeQueue,omitempty"`
	MergeQueuePosition int    `json:"mergeQueuePosition,omitempty"`
	MergeQueueState    string `json:"mergeQueueState,omitempty"`
	AutoMerge          bool   `json:"autoMerge,omitempty"`
	ChecksState        string `json:"checksState,omitempty"` // SUCCESS, FAILURE, PENDING, ERROR, EXPECTED
	Body               string `json:"-"`
	ClosingIssues      []int  `json:"-"`
}

type prEntry struct {
	at  time.Time
	prs []PRInfo
}

const openPRsQuery = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: [OPEN], first: 50, orderBy: {field: UPDATED_AT, direction: DESC}) {
      nodes {
        number
        title
        url
        isDraft
        state
        body
        reviewDecision
        mergeStateStatus
        headRefName
        mergeQueueEntry { state position }
        autoMergeRequest { enabledAt }
        closingIssuesReferences(first: 10) { nodes { number } }
        commits(last: 1) {
          nodes {
            commit {
              statusCheckRollup { state }
            }
          }
        }
      }
    }
  }
}`

type graphqlOpenPRsResp struct {
	Data struct {
		Repository struct {
			PullRequests struct {
				Nodes []struct {
					Number           int    `json:"number"`
					Title            string `json:"title"`
					URL              string `json:"url"`
					IsDraft          bool   `json:"isDraft"`
					State            string `json:"state"`
					Body             string `json:"body"`
					ReviewDecision   string `json:"reviewDecision"`
					MergeStateStatus string `json:"mergeStateStatus"`
					HeadRefName      string `json:"headRefName"`
					MergeQueueEntry  *struct {
						State    string `json:"state"`
						Position int    `json:"position"`
					} `json:"mergeQueueEntry"`
					AutoMergeRequest *struct {
						EnabledAt string `json:"enabledAt"`
					} `json:"autoMergeRequest"`
					ClosingIssuesReferences struct {
						Nodes []struct {
							Number int `json:"number"`
						} `json:"nodes"`
					} `json:"closingIssuesReferences"`
					Commits struct {
						Nodes []struct {
							Commit struct {
								StatusCheckRollup *struct {
									State string `json:"state"`
								} `json:"statusCheckRollup"`
							} `json:"commit"`
						} `json:"nodes"`
					} `json:"commits"`
				} `json:"nodes"`
			} `json:"pullRequests"`
		} `json:"repository"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// openPRs fetches up to 50 recently updated open PRs for r via GitHub GraphQL, cached for issueTTL.
func (f *Factory) openPRs(ctx context.Context, r Repo) ([]PRInfo, error) {
	f.imu.Lock()
	e, ok := f.prcache[r.Name]
	f.imu.Unlock()
	if ok && time.Since(e.at) < issueTTL {
		return e.prs, nil
	}
	owner, name, ok := strings.Cut(r.Name, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("invalid repo name %q", r.Name)
	}
	out, err := f.ghRun(ctx, "", "", "api", "graphql",
		"-f", "query="+openPRsQuery,
		"-f", "owner="+owner,
		"-f", "name="+name)
	if err != nil {
		return nil, err
	}
	var resp graphqlOpenPRsResp
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("unexpected GraphQL PR output: %w", err)
	}
	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("graphql: %s", resp.Errors[0].Message)
	}
	nodes := resp.Data.Repository.PullRequests.Nodes
	prs := make([]PRInfo, 0, len(nodes))
	for _, n := range nodes {
		p := PRInfo{
			Number:           n.Number,
			Title:            n.Title,
			URL:              n.URL,
			Draft:            n.IsDraft,
			State:            strings.ToLower(n.State),
			ReviewDecision:   n.ReviewDecision,
			MergeStateStatus: n.MergeStateStatus,
			HeadRefName:      n.HeadRefName,
			Body:             n.Body,
			AutoMerge:        n.AutoMergeRequest != nil,
		}
		if n.MergeQueueEntry != nil {
			p.InMergeQueue = true
			p.MergeQueuePosition = n.MergeQueueEntry.Position
			p.MergeQueueState = n.MergeQueueEntry.State
		}
		for _, ci := range n.ClosingIssuesReferences.Nodes {
			p.ClosingIssues = append(p.ClosingIssues, ci.Number)
		}
		if len(n.Commits.Nodes) > 0 && n.Commits.Nodes[0].Commit.StatusCheckRollup != nil {
			p.ChecksState = n.Commits.Nodes[0].Commit.StatusCheckRollup.State
		}
		prs = append(prs, p)
	}
	f.imu.Lock()
	if f.prcache == nil {
		f.prcache = map[string]prEntry{}
	}
	f.prcache[r.Name] = prEntry{at: time.Now(), prs: prs}
	f.imu.Unlock()
	return prs, nil
}

type threadPR struct {
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	URL        string `json:"url"`
	State      string `json:"state"`
}

func parseThreadPRs(raw json.RawMessage) []threadPR {
	if len(raw) == 0 {
		return nil
	}
	var prs []threadPR
	if json.Unmarshal(raw, &prs) != nil {
		return nil
	}
	return prs
}

var closingRefRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+#(\d+)\b`)

func prMatchesIssue(p PRInfo, issueNum int) bool {
	for _, n := range p.ClosingIssues {
		if n == issueNum {
			return true
		}
	}
	prefix := strconv.Itoa(issueNum) + "_"
	if strings.HasPrefix(p.HeadRefName, prefix) {
		return true
	}
	for _, m := range closingRefRe.FindAllStringSubmatch(p.Body, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n == issueNum {
			return true
		}
	}
	return false
}
