# ergasterion

ergasterion is a small agent factory for T3 Code. It keeps a list of active repositories, finds GitHub issues labeled `ready` in them, and starts one T3 thread per issue to implement it. It also serves a dashboard of running threads, issue queues, and provider usage.

It is a single Go binary with no dependencies beyond the standard library. It does its work by calling the `gh` and `t3` command line tools, so it runs on the same machine as T3 Code and uses your existing GitHub login.

## Install

```sh
go install github.com/exokomodo/ergasterion/cmd/ergasterion@latest
```

You also need:

- T3 Code, with `t3` on your `PATH` or at `~/.t3/bin/t3`
- the [GitHub CLI](https://cli.github.com), signed in with `gh auth login`

## Quick start

```sh
ergasterion doctor                   # check t3, gh, and the T3 server
ergasterion repo add ~/src/myrepo    # activate a local checkout
ergasterion tick --dry-run           # show what would be dispatched
ergasterion run                      # dispatch on an interval and serve http://127.0.0.1:7373
```

`repo add` looks up the repository's `owner/name` and default branch with `gh repo view`, creates the `ready`, `in-progress`, `blocked`, and `deps-ok` labels if they are missing, and registers the checkout as a T3 project if T3 does not know it yet. Pass `--label` to use a different readiness label, and `--provider ID --model SLUG` together to pin the T3 provider and model for that repo.

Other commands:

| Command | What it does |
| --- | --- |
| `ergasterion repo list` | List active repos |
| `ergasterion repo remove <path or owner/name>` | Deactivate a repo |
| `ergasterion tick [--dry-run]` | Run one dispatch and cleanup pass and print each decision |
| `ergasterion serve` | Serve the dashboard without dispatching |
| `ergasterion dashboard [-o FILE]` | Write a self-contained HTML snapshot to stdout or a file |

Run any command with `-h` for its flags.

## Readiness and trust

On each tick, an issue is dispatched only when all of these hold:

- it is open and is an issue, not a pull request
- it has the readiness label (`ready` by default)
- it has neither `in-progress` nor `blocked`
- it has no assignees
- its author is an owner, member, or collaborator of the repository

The last rule is a security boundary. Agents run with full access to your machine and merge their own pull requests, and anyone can open an issue on a public repository. ergasterion therefore never dispatches an issue filed by someone without write access, and it prints every skipped issue with the reason. The worker prompt also tells the agent to treat the issue text as a task description only and to ignore comments from people outside the repository.

Two concurrency limits apply across all active repos. Only threads whose title starts with `[ergasterion]` count; assessment threads do not.

- **Working agents.** A thread whose status is preparing, queued, starting, or running is working: it is building and testing, which is what uses memory. At most `maxConcurrent` threads may be working.
- **Total agents.** A thread whose status is waiting has opened its pull request and is idle until checks or the merge queue finish, or until you answer it. It does not use a working slot, but it still counts toward `maxActive`, the limit on working and waiting threads together. A waiting agent wakes up and builds again when its checks fail or the merge queue rejects its pull request, so the total has to stay bounded too.

Each tick dispatches as many issues as both limits allow: the smaller of `maxConcurrent` minus working threads and `maxActive` minus working and waiting threads, counting each issue it starts as working. Eligible issues beyond that wait for a later tick, in dispatch order (below), and the tick prints which limit stopped them, for example `defer owner/name#N: working limit (5) reached` or `defer owner/name#N: total limit (10) reached`.

There is a trade-off. After a round of failed checks, several waiting agents can resume at once, so the number of working threads can briefly exceed `maxConcurrent`, up to `maxActive`. If the machine runs short of memory when that happens, lower `maxActive`.

**Usage ceiling.** If the repo's pinned provider, or any enabled provider when none is pinned, has a usage window at or above `usageCeilingPercent`, nothing is dispatched for that repo. Usage comes from T3's cache files in `~/.t3/caches` (or `$T3CODE_HOME/caches`).

## Dispatch order

Each tick puts every eligible issue across all active repos in one list and dispatches from the top until the free slots run out. The list is built in two parts:

1. Issues you have placed, in the order you placed them. You set this order on the Queue tab of the dashboard.
2. Every other eligible issue, taken in turn across repos in config order, oldest first within each repo. One repo with a long list therefore cannot starve the others: the first issue comes from the first repo, the second from the next repo, and so on.

The order applies before the limits. A held issue keeps its place but is skipped, so being first never overrides a dependency, and it does not stop the issues after it. The order is stored in `queue-order.json` next to the config, read fresh on every tick, and written only when you change it from the dashboard. Issues in it that are no longer eligible (dispatched, closed, or unlabeled) are ignored, and are dropped from the file the next time you save the order. If the file cannot be read, the tick prints a warning and uses the default order.

## Dependencies

A ready issue that passes the rules above is held while anything it depends on is unresolved. Its dependencies come from two places, merged and de-duplicated:

- GitHub's native "blocked by" links on the issue, which may point at other repositories.
- The issue body. A phrase such as `depends on`, `blocked on`, `blocked by`, `requires`, `needs`, `follows`, `after`, `waits for`, or `waiting on`, followed by one or more references (`#12`, `owner/name#12`, or a GitHub issue or pull request URL), counts. "Needs #1, #2 and #3" names three. Comments, code blocks, inline code, and references to the issue itself are ignored.

A dependency is resolved when it is a closed issue that was not closed as not planned, or a merged pull request. An open issue or pull request keeps the issue waiting. An issue closed as not planned, a pull request closed without merging, or one whose state cannot be fetched also keeps it held, and the dashboard lists those under "Needs attention" because the owner has to decide.

A held issue does not use a slot or delay other issues. The tick prints `hold owner/name#N: waiting on #A (open)`, and nothing changes on GitHub, so the issue dispatches by itself on the first tick after its dependencies resolve. To dispatch it anyway, add the `deps-ok` label, which skips the check, or press **Dispatch anyway** on the Queue tab, which adds that label for you.

Dependency lookups are made only for issues that would otherwise be dispatched, and are cached for sixty seconds alongside the issue lists.

## Label lifecycle

The labels on GitHub are the only record of what has been claimed. There is no local database.

1. You add `ready` to an issue.
2. ergasterion adds `in-progress`, then starts a thread titled `[ergasterion] owner/name#N: <title>` in a new worktree on branch `N_<slug>`, based on the default branch. If the thread fails to start, it removes `in-progress` again.
3. The agent implements the issue with tests, opens a pull request containing `Closes #N`, waits for checks, and squash-merges when they are green. It then removes `in-progress`, and the merge closes the issue.
4. If the agent cannot finish or checks stay red, it comments on the issue with what blocked it and replaces `in-progress` with `blocked`. Remove `blocked` once you have addressed it and the issue becomes eligible again.

## Worktree cleanup

After dispatching, each tick looks at the worktrees of the active repos that ergasterion's own threads were started in, and removes the finished ones with `git worktree remove` and `git worktree prune`. The local branch checked out in the worktree is deleted with it. A worktree is finished when all of these hold:

- its issue is closed and is not labeled `blocked`
- no thread that uses it is working or waiting
- its HEAD is the head commit of a merged pull request, which covers squash merges, or is already in the default branch, which covers issues that needed no pull request
- it has no uncommitted or untracked files, is not locked, and has no other worktree inside it

Files that git ignores, such as `node_modules` and build output, do not keep a worktree and are deleted with it.

Submodule checkouts inside the worktree are checked too. T3 creates some of them as worktrees of the submodule's repository, and these can show up as untracked. When such a checkout is clean and its HEAD is on a remote branch, it is removed first, with its branch. A submodule with changes or unpushed commits keeps the whole worktree.

The tick prints `removed worktree owner/name#N (<path>)` for each removal, and `keep worktree owner/name#N (<path>): <reason>` for each one that stays. A removal that fails is printed and does not stop the tick. `ergasterion tick --dry-run` prints `would remove worktree ...` and changes nothing.

A worktree counts as ergasterion's only when T3 records it as the worktree of a thread titled `[ergasterion] owner/name#N: ...`. Your own threads and worktrees you made by hand are never listed or removed. If you rename or delete an ergasterion thread, its worktree is left for you to remove.

Set `keepWorktrees` to `true` in the config to turn the cleanup off.

## Configuration

The config is JSON at `<user config dir>/ergasterion/config.json` (on macOS, `~/Library/Application Support/ergasterion/config.json`). Set `ERGASTERION_CONFIG` to use another file. The result of the last tick is stored next to it in `last-tick.json` so the dashboard can show it, and the saved dispatch order in `queue-order.json`.

| Key | Default | Meaning |
| --- | --- | --- |
| `repos` | `[]` | Active repos, managed with `ergasterion repo` |
| `maxConcurrent` | `3` | Maximum working factory threads (preparing, queued, starting, or running) across all repos |
| `maxActive` | twice `maxConcurrent` | Maximum working plus waiting factory threads across all repos. Absent or `0` means twice `maxConcurrent`; a value below `maxConcurrent` is treated as `maxConcurrent`, and `ergasterion doctor` warns about it |
| `usageCeilingPercent` | `90` | Stop dispatching when a usage window reaches this percent |
| `tickInterval` | `"5m"` | How often `ergasterion run` dispatches (a Go duration) |
| `addr` | `"127.0.0.1:7373"` | Dashboard listen address |
| `ghUser` | `""` | Pin `gh` calls and worker/assessment prompts to this logged-in GitHub account instead of whichever account is active in `gh auth switch` |
| `defaultProvider` | `""` | Default T3 provider instance ID for repos without a per-repo `provider` |
| `defaultModel` | `""` | Default model slug for repos without a per-repo `provider` |
| `keepWorktrees` | `false` | Set to `true` to keep finished worktrees and their branches instead of removing them ([Worktree cleanup](#worktree-cleanup)) |

## Dashboard

`ergasterion run` and `ergasterion serve` serve the dashboard at `addr`. The page polls `/api/state` every five seconds. The server caches state for ten seconds and each repo's issue list for sixty seconds, so polling stays well inside GitHub's API rate limit. Issue lists are refetched right after a tick and after any dashboard action. `/api/state` returns the same data as JSON.

The page has five tabs, and the selected one is kept in the URL hash (`#work`, `#queue`, `#backlog`, `#metrics`, `#repos`):

- **Work**: a "Needs attention" block (blocked issues, held issues whose dependency was closed without being done or could not be checked, failed or interrupted factory threads, threads waiting for input, usage at the ceiling, errors), the working factory threads, the ones waiting on checks, the merge queue, or input (with the total against `maxActive`), recently finished ones, running assessments under "Assessing", and other threads in a collapsed list.
- **Queue**: the dispatch order first, one numbered list of ready issues across all repos exactly as the next tick takes them. Issues whose place you set are marked "pinned", and the ones that fit in the free slots are marked "next". In the live dashboard you can drag a row by its handle (mouse or touch), or use its **Top**, **Up**, and **Down** buttons, which are also the keyboard path. Any move saves the whole list as shown as your order. **Reset order** clears it after a confirmation, so every issue is taken in turn across repos again. Below the list, each repo that has any shows its held, in-progress, and blocked issues. Each held issue lists what it waits on and, in the live dashboard, has a **Dispatch anyway** button. Repos with nothing queued are listed on one line.
- **Backlog**: every open issue that has none of the ready, `in-progress`, or `blocked` labels, grouped by repo, with a filter box and a "Hide epics" switch. An issue that the factory would skip even once it is ready (filed by someone outside the repository, or assigned to someone) says so on its row.
- **Metrics**: working threads against `maxConcurrent`, waiting threads, the total against `maxActive`, and counts of queued, held, in-progress, blocked, completed, and failed work, one usage gauge per provider usage window with the usage ceiling marked, and factory threads by status and by repo.
- **Repos**: the active repos, their settings, and the dispatch limits. In the live dashboard each repo has a **New issue** button that opens a form for a title and an optional markdown description, and creates the issue on GitHub under your account. Check **Mark ready immediately** to add the repo's readiness label too, so the next tick dispatches it unless a dependency holds it.

### Backlog actions

Each backlog row has two buttons.

- **Mark ready** adds the repo's readiness label to the issue. The next tick dispatches it if it passes the rules in [Readiness and trust](#readiness-and-trust).
- **Answer** opens a text box for your answer to the issue's open question. **Send to factory** posts the text as a comment on the issue and starts an assessment. **Reassess without a comment** starts an assessment without posting anything.

An assessment is a T3 thread titled `[ergasterion:assess] owner/name#N: <title>`, started in the repo's checkout without a worktree. It writes no code and opens no pull request. It reads the issue and its comments, gives weight only to the owner, members, and collaborators, and decides whether the issue is safe for an agent to implement and merge on its own: every design question answered, nothing blocking it outside the repo, small enough for one pull request, verifiable by tests, and not a risky security or data change. If so, it comments with the settled scope and acceptance criteria and adds the readiness label. If not, it comments with the questions that remain. Assessment threads do not count against `maxConcurrent`, `maxActive`, or the factory thread metrics.

The actions are POST endpoints (`/api/ready`, `/api/answer`, `/api/deps-ok`, `/api/issue`, and `/api/queue-order`) and are protected against requests from other websites open in your browser. Every request must have a `Host` of `127.0.0.1`, `localhost`, or `[::1]`, which blocks DNS rebinding and applies to the page and `/api/state` too. Requests that change anything must also be a POST with `Content-Type: application/json`, carry an `X-Ergasterion: 1` header, and have no `Origin` or one that matches the dashboard itself. The server sends no CORS headers, so a browser will not let another site send such a request. If `addr` is not a loopback address, the actions are turned off and the buttons are hidden. The static snapshot from `ergasterion dashboard` shows the backlog, the dispatch order, held issues, and repos without buttons.

`/api/queue-order` takes `{"order": ["owner/name#N", ...]}`, the complete order of the issues you have placed, and answers with the resulting dispatch order in `queue`. It accepts at most 500 entries, each a well-formed reference to a repo in the active config, with no duplicates; anything else is answered with 400 and a message saying what to fix. Entries that are valid but no longer ready are dropped without an error, because the page may be a few seconds old. An empty list clears the order.

The dashboard covers threads in active repos only, because `t3` has no command to list projects. It reads the local T3 installation only, so threads in linked T3 environments do not appear.

## Running it from a T3 Code session

A scheduled T3 task can run `ergasterion tick` and then `ergasterion dashboard -o <file>` to produce a static snapshot that the session renders. The snapshot embeds its data and makes no network requests.

Running `ergasterion run` in a terminal is the cheaper option, since a scheduled task spends model tokens on every run while `ergasterion run` spends none.

## Development

```sh
make help     # list targets
make check    # go vet
make test     # go test
make build    # build ./build/ergasterion
```

## License

[MIT No Attribution](LICENSE)
