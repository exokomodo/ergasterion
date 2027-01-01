package factory

import (
	"sort"
	"strings"
)

// ThreadSummary is the lightweight thread metadata attached to a Kanban board card.
type ThreadSummary struct {
	ThreadID        string `json:"threadId"`
	Status          string `json:"status"`
	Link            string `json:"link,omitempty"`
	Provider        string `json:"provider,omitempty"`
	Model           string `json:"model,omitempty"`
	WaitingForInput bool   `json:"waitingForInput,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	UpdatedAt       string `json:"updatedAt,omitempty"`
}

func summarizeThread(t Thread) *ThreadSummary {
	return &ThreadSummary{
		ThreadID:        t.ThreadID,
		Status:          t.Status,
		Link:            t.Link,
		Provider:        t.ProviderInstanceID,
		Model:           t.Model,
		WaitingForInput: t.WaitingForInput,
		CreatedAt:       t.CreatedAt,
		UpdatedAt:       t.UpdatedAt,
	}
}

// BoardCard represents one issue or completed factory item in a Kanban column.
type BoardCard struct {
	Repo              string         `json:"repo"`
	Number            int            `json:"number"`
	Title             string         `json:"title"`
	URL               string         `json:"url"`
	Column            string         `json:"column"` // backlog, ready, blocked, in_progress, in_review, merging, done
	Substatus         string         `json:"substatus,omitempty"`
	Labels            []string       `json:"labels"`
	Assignees         []string       `json:"assignees"`
	AuthorAssociation string         `json:"authorAssociation,omitempty"`
	UpdatedAt         string         `json:"updatedAt,omitempty"`
	Dispatchable      bool           `json:"dispatchable,omitempty"`
	Note              string         `json:"note,omitempty"`
	Assessing         bool           `json:"assessing,omitempty"`
	AssessLink        string         `json:"assessLink,omitempty"`
	Position          int            `json:"position,omitempty"`
	Pinned            bool           `json:"pinned,omitempty"`
	Next              bool           `json:"next,omitempty"`
	Blockers          []Blocker      `json:"blockers,omitempty"`
	PR                *PRInfo        `json:"pr,omitempty"`
	Thread            *ThreadSummary `json:"thread,omitempty"`
}

// Board holds the 7 left-to-right Kanban columns of the dashboard.
type Board struct {
	Backlog    []BoardCard `json:"backlog"`
	Ready      []BoardCard `json:"ready"`
	Blocked    []BoardCard `json:"blocked"`
	InProgress []BoardCard `json:"inProgress"`
	InReview   []BoardCard `json:"inReview"`
	Merging    []BoardCard `json:"merging"`
	Done       []BoardCard `json:"done"`
}

const maxDoneCards = 25

type boardRepoData struct {
	repo    Repo
	issues  []Issue
	threads []Thread
	prs     []PRInfo
	held    map[int][]Blocker
}

func hasNeedsDesignLabel(is Issue) bool {
	for _, l := range is.Labels {
		n := strings.ToLower(strings.TrimSpace(l.Name))
		if n == "needs-design" || n == "needs design" || n == "needs_design" {
			return true
		}
	}
	return false
}

func buildBoard(inputs []boardRepoData, queue []QueueEntry, freeSlots int) Board {
	b := Board{
		Backlog:    []BoardCard{},
		Ready:      []BoardCard{},
		Blocked:    []BoardCard{},
		InProgress: []BoardCard{},
		InReview:   []BoardCard{},
		Merging:    []BoardCard{},
		Done:       []BoardCard{},
	}

	queuePos := make(map[string]QueueEntry, len(queue))
	for _, e := range queue {
		queuePos[issueKey(e.Repo, e.Number)] = e
	}

	openKeys := map[string]bool{}
	var readyCards []BoardCard
	var readyFallback []BoardCard
	doneByKey := map[string]BoardCard{}

	for _, rd := range inputs {
		r := rd.repo
		activeByNum := map[int]Thread{}
		latestByNum := map[int]Thread{}
		assessByNum := map[int]string{}
		for _, t := range rd.threads {
			if n, ok := titleNumber(t.Title, AssessPrefix, r.Name); ok && t.IsActive() {
				assessByNum[n] = t.Link
			}
			n, ok := titleNumber(t.Title, TitlePrefix, r.Name)
			if !ok {
				continue
			}
			if prev, exists := latestByNum[n]; !exists || t.UpdatedAt > prev.UpdatedAt {
				latestByNum[n] = t
			}
			if t.IsActive() || t.WaitingForInput {
				if prev, exists := activeByNum[n]; !exists || t.UpdatedAt > prev.UpdatedAt {
					activeByNum[n] = t
				}
			}
			if t.Status == "completed" {
				k := issueKey(r.Name, n)
				if prev, exists := doneByKey[k]; !exists || t.UpdatedAt > prev.UpdatedAt {
					title := t.Title
					if rest, cut := strings.CutPrefix(title, TitlePrefix+" "+r.Name+"#"+itoa(n)+": "); cut {
						title = rest
					}
					card := BoardCard{
						Repo:      r.Name,
						Number:    n,
						Title:     title,
						URL:       "https://github.com/" + r.Name + "/issues/" + itoa(n),
						Column:    "done",
						Substatus: "completed",
						Labels:    []string{},
						Assignees: []string{},
						UpdatedAt: t.UpdatedAt,
						Thread:    summarizeThread(t),
					}
					for _, tp := range parseThreadPRs(t.PullRequests) {
						if strings.EqualFold(tp.Repository, r.Name) && strings.EqualFold(tp.State, "merged") {
							card.PR = &PRInfo{
								Number: tp.Number,
								URL:    tp.URL,
								State:  "merged",
							}
						}
					}
					doneByKey[k] = card
				}
			}
		}

		for _, is := range rd.issues {
			if is.PullRequest != nil {
				continue
			}
			k := issueKey(r.Name, is.Number)
			openKeys[k] = true

			bi := backlogIssue(is)
			card := BoardCard{
				Repo:              r.Name,
				Number:            is.Number,
				Title:             is.Title,
				URL:               is.HTMLURL,
				Labels:            bi.Labels,
				Assignees:         bi.Assignees,
				AuthorAssociation: bi.AuthorAssociation,
				Dispatchable:      bi.Dispatchable,
				Note:              bi.Note,
			}
			if !is.UpdatedAt.IsZero() {
				card.UpdatedAt = is.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z")
			}
			if link, ok := assessByNum[is.Number]; ok {
				card.Assessing = true
				card.AssessLink = link
			}

			activeT, hasActiveT := activeByNum[is.Number]
			latestT, hasLatestT := latestByNum[is.Number]
			var mt *Thread
			if hasActiveT {
				tCopy := activeT
				mt = &tCopy
			} else if hasLatestT {
				tCopy := latestT
				mt = &tCopy
			}

			switch {
			case is.has(labelBlocked):
				card.Column = "blocked"
				card.Substatus = "blocked"
				if hasActiveT {
					card.Note = ""
					card.Thread = summarizeThread(activeT)
				}
				b.Blocked = append(b.Blocked, card)

			case is.has(labelInProgress) || hasActiveT:
				card.Note = ""
				if mt != nil {
					card.Thread = summarizeThread(*mt)
				}
				pr := matchOpenPR(r.Name, is.Number, rd.prs, mt)
				if pr != nil {
					pCopy := *pr
					card.PR = &pCopy
				}
				if pr != nil && !pr.Draft {
					switch {
					case pr.InMergeQueue:
						card.Column = "merging"
						card.Substatus = "merge-queue"
						b.Merging = append(b.Merging, card)
					case pr.AutoMerge:
						card.Column = "merging"
						card.Substatus = "auto-merge"
						b.Merging = append(b.Merging, card)
					case strings.EqualFold(pr.MergeStateStatus, "CLEAN"):
						card.Column = "merging"
						card.Substatus = "ready-to-merge"
						b.Merging = append(b.Merging, card)
					default:
						card.Column = "in_review"
						switch strings.ToUpper(pr.ReviewDecision) {
						case "CHANGES_REQUESTED":
							card.Substatus = "changes-requested"
						case "APPROVED":
							card.Substatus = "approved"
						default:
							card.Substatus = "in-review"
						}
						b.InReview = append(b.InReview, card)
					}
				} else {
					card.Column = "in_progress"
					switch {
					case hasActiveT && activeT.WaitingForInput:
						card.Substatus = "needs-input"
					case hasActiveT && activeT.IsWaiting():
						card.Substatus = "waiting"
					case hasActiveT:
						card.Substatus = "working"
					case pr != nil && pr.Draft:
						card.Substatus = "draft-pr"
					default:
						card.Substatus = "stale"
					}
					b.InProgress = append(b.InProgress, card)
				}

			case len(rd.held[is.Number]) > 0:
				card.Column = "blocked"
				card.Substatus = "held"
				card.Blockers = rd.held[is.Number]
				b.Blocked = append(b.Blocked, card)

			case is.has(r.Label):
				card.Column = "ready"
				if qe, ok := queuePos[k]; ok {
					card.Position = qe.Position
					card.Pinned = qe.Pinned
					card.Next = qe.Position-1 < freeSlots
					card.Substatus = "queued"
					readyCards = append(readyCards, card)
				} else {
					card.Substatus = "skipped"
					readyFallback = append(readyFallback, card)
				}

			case hasNeedsDesignLabel(is):
				card.Column = "blocked"
				card.Substatus = "needs-design"
				b.Blocked = append(b.Blocked, card)

			default:
				card.Column = "backlog"
				b.Backlog = append(b.Backlog, card)
			}
		}
	}

	sort.SliceStable(readyCards, func(i, j int) bool {
		return readyCards[i].Position < readyCards[j].Position
	})
	b.Ready = append(b.Ready, readyCards...)
	b.Ready = append(b.Ready, readyFallback...)

	var done []BoardCard
	for k, c := range doneByKey {
		if openKeys[k] {
			continue
		}
		done = append(done, c)
	}
	sort.SliceStable(done, func(i, j int) bool {
		return done[i].UpdatedAt > done[j].UpdatedAt
	})
	if len(done) > maxDoneCards {
		done = done[:maxDoneCards]
	}
	b.Done = append(b.Done, done...)
	return b
}

func matchOpenPR(repoName string, issueNum int, prs []PRInfo, t *Thread) *PRInfo {
	for i := range prs {
		if prMatchesIssue(prs[i], issueNum) {
			return &prs[i]
		}
	}
	if t != nil {
		var fallback *PRInfo
		for _, tp := range parseThreadPRs(t.PullRequests) {
			if strings.EqualFold(tp.Repository, repoName) && strings.EqualFold(tp.State, "open") && tp.Number > 0 {
				p := PRInfo{Number: tp.Number, URL: tp.URL, State: "open"}
				fallback = &p
			}
		}
		return fallback
	}
	return nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
