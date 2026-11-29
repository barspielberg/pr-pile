// Package config loads the rule list that drives the whole board.
package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/barspielberg/pr-pile/internal/shelltmpl"
	"gopkg.in/yaml.v3"
)

// Rule is one section of the board. Order is meaning: a PR is shown under the
// first rule that matches it, so moving a rule up widens it at the expense of
// everything below.
type Rule struct {
	Name  string `yaml:"name"`
	Query string `yaml:"query"`
	Limit int    `yaml:"limit"`
	Tree  bool   `yaml:"tree"`
	// Author shows the PR author's initials. Off by default and set per rule:
	// a rule like author:@me is all one person, so the column would be dead
	// weight there.
	Author bool `yaml:"author"`
	// Repos narrows the rule to these repos, by label. Empty means every
	// declared repo.
	Repos []string `yaml:"repos"`
	// Badges names the badges this rule's rows show. Left out, a rule shows
	// every badge; `badges: []` shows none, for a rule whose PRs are not
	// worth a script run each.
	Badges *[]string `yaml:"badges"`
}

// ShowsBadge reports whether the rule's rows draw the named badge.
func (r Rule) ShowsBadge(name string) bool {
	if r.Badges == nil {
		return true
	}
	return slices.Contains(*r.Badges, name)
}

// Repo is one repo the board reads. Every repo is declared here rather than
// picked out of query text, so the config says plainly what the board covers.
type Repo struct {
	Name string `yaml:"name"` // owner/name
	// Path is where the repo is checked out, for {{.RepoPath}}.
	Path string `yaml:"path"`
	// Label names the repo on the board; it defaults to the part after the
	// slash. See Tag.
	Label string `yaml:"label"`
}

// Tag is how the board names the repo: in its column, in label#N, and in a
// rule's repos list.
func (r Repo) Tag() string {
	if r.Label != "" {
		return r.Label
	}
	_, name, _ := strings.Cut(r.Name, "/")
	return name
}

// Action is a shell command bound to a key. The tool knows nothing about
// worktrees or editors; it renders the template and runs whatever it gets.
type Action struct {
	Key  string `yaml:"key"`
	Name string `yaml:"name"`
	Run  string `yaml:"run"`
	Mode string `yaml:"mode"` // background (default) | suspend
	// Multi opts an action into running once for a whole selection, with the
	// plural template fields. Default off: the singular fields already shipped
	// and cannot change meaning, so an action written before selections
	// existed keeps doing exactly what it did.
	Multi bool `yaml:"multi"`
}

// Badge is a shell command whose output is drawn on every row it applies to,
// after the title. It runs off the UI goroutine and its answer is cached for
// TTL, so a slow script costs a late badge, never a slow board.
type Badge struct {
	Name string `yaml:"name"`
	// Run takes the action template fields. The output's first line is the
	// badge; empty output draws nothing.
	Run string `yaml:"run"`
	// Color is one of the board's own tokens, so a badge follows the theme
	// and NO_COLOR like everything else.
	Color string `yaml:"color"`
	// Side is left, right after the title, or right, just before the author.
	Side     string        `yaml:"side"`
	MaxWidth int           `yaml:"max_width"`
	TTL      time.Duration `yaml:"ttl"`
	Timeout  time.Duration `yaml:"timeout"`
}

// WithDefaults fills every field left out of the config.
func (b Badge) WithDefaults() Badge {
	if b.Color == "" {
		b.Color = "muted"
	}
	if b.Side == "" {
		b.Side = "left"
	}
	if b.MaxWidth == 0 {
		b.MaxWidth = 20
	}
	if b.TTL == 0 {
		b.TTL = 5 * time.Minute
	}
	if b.Timeout == 0 {
		b.Timeout = 10 * time.Second
	}
	return b
}

var badgeColors = map[string]bool{"fg": true, "muted": true, "ok": true, "attention": true, "error": true, "accent": true}

type Config struct {
	Repos   []Repo        `yaml:"repos"`
	Refresh time.Duration `yaml:"refresh"`
	Rules   []Rule        `yaml:"rules"`
	Actions []Action      `yaml:"actions"`
	Badges  []Badge       `yaml:"badges"`
	// BadgeWorkers caps how many badge scripts run at once. Zero means the
	// default, so a config written before badges needs no new key.
	BadgeWorkers int   `yaml:"badge_workers"`
	Watch        Watch `yaml:"watch"`
}

// Workers is BadgeWorkers with the default filled in.
func (c Config) Workers() int {
	if c.BadgeWorkers == 0 {
		return 4
	}
	return c.BadgeWorkers
}

// Watch configures how `m` announces changes. It has no interval of its own:
// watched PRs are checked on every refresh, so `refresh` is the one clock.
type Watch struct {
	// Notify is where a change is announced beyond the status line: osc (the
	// default, OSC 9 to the terminal), command or none.
	Notify string `yaml:"notify"`
	// Command runs through sh -c for notify: command, with the change in
	// PILE_TITLE, PILE_MESSAGE, PILE_URL, PILE_NUMBER and PILE_EVENTS rather
	// than in the command text, since titles are remote text.
	Command string `yaml:"command"`
}

// Rule queries are fetched in parallel but revealed in order, so a slow rule
// near the top stalls everything under it. Cheap, high-value rules go first.
//
// No repo is set here: it is the one value that cannot be guessed, so it comes
// from the config file.
func Default() Config {
	return Config{
		Refresh: 3 * time.Minute,
		Rules: []Rule{
			{Name: "Mine", Query: "author:@me", Limit: 50, Tree: true},
			{Name: "Needs my review", Query: "review-requested:@me -review:approved", Limit: 50, Author: true},
			{Name: "Involved", Query: "involves:@me -author:@me", Limit: 20, Author: true},
			{Name: "All open", Query: "draft:false", Limit: 20, Author: true},
		},
	}
}

// starterConfig is written on first run so there is something to edit rather
// than a bare error. Rules mirror Default() so the file is the single source of
// truth from then on.
const starterConfig = `# pile configuration.
# Rules are an ordered list: a PR is shown under the FIRST rule that matches it,
# so ordering is the configuration. Queries are GitHub search syntax, scoped to
# the repos and to open PRs automatically.

# Every repo the board reads. A rule covers all of them unless it lists some
# under its own repos:, by label. With more than one repo, each row shows its
# repo's label.
repos:
  - name: %s
    # path: ~/Repos/%[1]s   # where it is checked out, for {{.RepoPath}}
    # label: short          # defaults to the part after the slash

refresh: 3m

rules:
  # A chain is drawn from the PRs in this section only, and limit truncates
  # before that happens. A GitHub native stack marks what it is missing with a
  # dashed ╎; a chain found by branch cannot, so keep a tree rule's limit above
  # the number of PRs it matches or such a chain can lose its base unseen.
  - name: Mine
    query: author:@me
    tree: true          # group stacked PRs into a chain
    limit: 50

  # -review:approved drops PRs somebody else has already approved. Note that
  # GitHub removes a PR from review-requested:@me once *you* approve it.
  - name: Needs my review
    query: review-requested:@me -review:approved
    author: true        # show the author's initials; pointless where it is you
    limit: 50

  # Review requested from a team you belong to rather than from you personally.
  # This also covers CODEOWNERS, which GitHub turns into team review requests.
  # Note this is not the same as "PRs written by that team" -- GitHub has no
  # qualifier for that; enumerate the members as author:a author:b instead,
  # which ORs. https://barspielberg.github.io/pr-pile/guide/team-board/ works a
  # team-based board through.
  # - name: My team's
  #   query: team-review-requested:ORG/TEAM

  - name: Involved
    query: involves:@me -author:@me
    author: true
    limit: 20

  - name: All open
    query: draft:false
    author: true
    limit: 20

# Actions run a shell command for the selected PR. Available template fields:
# {{.Number}} {{.Repo}} {{.RepoPath}} {{.Branch}} {{.Base}} {{.URL}}
# {{.Author}}
# Repo and RepoPath are the PR's own repo's name and path from repos: above.
# Branch, Base, URL and Author are passed only when they hold no shell syntax,
# so they are safe anywhere in the command. The PR title is not a field.
# actions:
#   - key: w
#     name: worktree
#     run: wt switch -x nvim pr:{{.Number}}
#   - key: v
#     name: review
#     run: tuicr pr {{.Number}}
#     mode: suspend     # hand over the terminal; default is background

# Badges show a script's answer on each row, after the title: a ticket's
# status, a deploy, a dirty worktree. run takes the action fields above and
# runs in the background; its first line of output is the badge. A rule can
# list the badges it shows with badges: [jira], or none with badges: [].
# badges:
#   - name: jira
#     run: jira-status {{.Branch}}
#     color: accent     # fg, muted (default), ok, attention, error, accent
#     side: left        # left (default) after the title, or right
#     max_width: 12     # default 20
#     ttl: 10m          # how long an answer is kept; default 5m
#     timeout: 5s       # default 10s
# badge_workers: 4      # badge scripts that run at once
`

// Path follows the XDG convention rather than os.UserConfigDir, which on macOS
// returns ~/Library/Application Support -- not where a terminal tool's config
// belongs, and not where the rest of this user's tooling lives.
func Path() string {
	if p := os.Getenv("PILE_CONFIG"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "pile", "config.yml")
}

// Load reads the config file, writing a starter one if none exists.
func Load() (Config, error) {
	cfg := Default()
	path := Path()
	if path == "" {
		return cfg, fmt.Errorf("cannot locate a config directory")
	}

	data, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		repo, rerr := detectRepo()
		if rerr != nil {
			return cfg, fmt.Errorf("no config at %s and no repo to infer one from: %w", path, rerr)
		}
		if werr := writeStarter(path, repo); werr != nil {
			return cfg, werr
		}
		cfg.Repos = []Repo{{Name: repo}}
		return cfg, cfg.Validate()
	case err != nil:
		return cfg, fmt.Errorf("read %s: %w", path, err)
	}

	if err := legacyRepo(data); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}

	// Decode over the defaults so an absent key keeps its default rather than
	// zeroing; an explicit `rules:` list replaces the defaults wholesale.
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return cfg, fmt.Errorf("parse %s: %w", path, err)
		}
		return cfg, fmt.Errorf("parse %s: multiple YAML documents are not supported", path)
	}
	return cfg, cfg.Validate()
}

// legacyRepo turns a config from before repos: into a message that says how to
// convert it, rather than the bare unknown-field error the strict decode gives.
func legacyRepo(data []byte) error {
	var old struct {
		Repo     string `yaml:"repo"`
		RepoPath string `yaml:"repoPath"`
	}
	if yaml.Unmarshal(data, &old) != nil || (old.Repo == "" && old.RepoPath == "") {
		return nil
	}
	hint := "repos:\n  - name: " + old.Repo
	if old.RepoPath != "" {
		hint += "\n    path: " + old.RepoPath
	}
	return fmt.Errorf("repo and repoPath are now a repos: list. Replace them with:\n\n%s", hint)
}

func writeStarter(path, repo string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	body := fmt.Sprintf(starterConfig, repo)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// detectRepo asks gh for the current directory's repo, so first run in a
// checkout needs no arguments. A var so tests can stub out gh.
var detectRepo = func() (string, error) {
	out, err := exec.Command("gh", "repo", "view", "--json", "nameWithOwner", "-q", ".nameWithOwner").Output()
	if err != nil {
		return "", fmt.Errorf("run pile once from a GitHub checkout, or write a config with a repos: list")
	}
	repo := strings.TrimSpace(string(out))
	if repo == "" {
		return "", fmt.Errorf("gh returned no repo name")
	}
	return repo, nil
}

func validRepo(repo string) bool {
	parts := strings.Split(repo, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] != "" &&
		strings.TrimSpace(repo) == repo && strings.IndexFunc(repo, unicode.IsSpace) < 0
}

func (c Config) Validate() error {
	if err := c.validateRepos(); err != nil {
		return err
	}
	if len(c.Rules) == 0 {
		return fmt.Errorf("at least one rule is required")
	}
	for i, r := range c.Rules {
		if strings.TrimSpace(r.Name) == "" {
			return fmt.Errorf("rule %d: name is required", i+1)
		}
		if strings.TrimSpace(r.Query) == "" {
			return fmt.Errorf("rule %q: query is required", r.Name)
		}
		if r.Limit < 0 || r.Limit > 100 {
			return fmt.Errorf("rule %q: limit must be 0 or between 1 and 100", r.Name)
		}
		// GitHub ORs repo: qualifiers, so one in a query would widen the rule
		// past its repos rather than narrow it.
		if repos := queryRepos(r.Query); len(repos) > 0 {
			return fmt.Errorf("rule %q: list repos under repos: by label rather than repo:%s in the query", r.Name, repos[0])
		}
		for _, tag := range r.Repos {
			if _, ok := c.repoTagged(tag); !ok {
				return fmt.Errorf("rule %q: no repo is labelled %q", r.Name, tag)
			}
		}
		if r.Badges != nil {
			for _, name := range *r.Badges {
				if !slices.ContainsFunc(c.Badges, func(b Badge) bool { return b.Name == name }) {
					return fmt.Errorf("rule %q: no badge is named %q", r.Name, name)
				}
			}
		}
	}
	if err := c.validateBadges(); err != nil {
		return err
	}
	seen := make(map[string]bool, len(c.Actions))
	for i, a := range c.Actions {
		if strings.TrimSpace(a.Key) == "" || strings.IndexFunc(a.Key, unicode.IsControl) >= 0 {
			return fmt.Errorf("action %d: key is required and cannot contain control characters", i+1)
		}
		if reservedActionKeys[a.Key] {
			return fmt.Errorf("action %q: key %q is reserved", a.Name, a.Key)
		}
		if seen[a.Key] {
			return fmt.Errorf("action %q: key %q is already bound", a.Name, a.Key)
		}
		seen[a.Key] = true
		if strings.TrimSpace(a.Name) == "" {
			return fmt.Errorf("action %d: name is required", i+1)
		}
		if strings.TrimSpace(a.Run) == "" {
			return fmt.Errorf("action %q: run is required", a.Name)
		}
		if a.Mode != "" && a.Mode != "background" && a.Mode != "suspend" {
			return fmt.Errorf("action %q: mode must be background or suspend", a.Name)
		}
	}
	switch c.Watch.Notify {
	case "", "osc", "none":
	case "command":
		if strings.TrimSpace(c.Watch.Command) == "" {
			return fmt.Errorf("watch.notify is command but watch.command is empty")
		}
	default:
		return fmt.Errorf("watch.notify must be osc, command or none")
	}
	return nil
}

var reservedActionKeys = map[string]bool{
	"ctrl+c": true, "q": true, "esc": true, "/": true, "n": true, "N": true,
	// The selection keys. A config that bound these would be dead config --
	// the builtin wins -- and the guide's rule is that a taken key is refused
	// loudly rather than silently ignored.
	"v": true, " ": true, "space": true, "m": true,
	"enter": true, "o": true, "r": true, "d": true, "y": true, "Y": true, "?": true,
	"S": true,
	"j": true, "down": true, "k": true, "up": true, "l": true, "right": true,
	"h": true, "left": true, "g": true, "home": true, "G": true, "end": true,
	"ctrl+d": true, "ctrl+u": true, "pgdown": true, "pgup": true,
}

// validateBadges refuses at startup what would otherwise fail on every row at
// every TTL. A GitHub value a badge refuses can only be known per PR.
func (c Config) validateBadges() error {
	if c.BadgeWorkers < 0 {
		return fmt.Errorf("badge_workers must be at least 1")
	}
	seen := make(map[string]bool, len(c.Badges))
	for i, b := range c.Badges {
		if strings.TrimSpace(b.Name) == "" {
			return fmt.Errorf("badge %d: name is required", i+1)
		}
		if seen[b.Name] {
			return fmt.Errorf("badge %q is defined twice", b.Name)
		}
		seen[b.Name] = true
		if strings.TrimSpace(b.Run) == "" {
			return fmt.Errorf("badge %q: run is required", b.Name)
		}
		if err := shelltmpl.Check(b.Run, false); err != nil {
			return fmt.Errorf("badge %q: %w", b.Name, err)
		}
		if shelltmpl.Mentions(b.Run, "Title") {
			return fmt.Errorf("badge %q: .Title is not available; use gh pr view {{.Number}} --repo {{.Repo}} --json title --jq .title", b.Name)
		}
		if b.Color != "" && !badgeColors[b.Color] {
			return fmt.Errorf("badge %q: color must be fg, muted, ok, attention, error or accent", b.Name)
		}
		if b.Side != "" && b.Side != "left" && b.Side != "right" {
			return fmt.Errorf("badge %q: side must be left or right", b.Name)
		}
		if b.MaxWidth < 0 {
			return fmt.Errorf("badge %q: max_width must be at least 1", b.Name)
		}
		if b.TTL < 0 || b.Timeout < 0 {
			return fmt.Errorf("badge %q: ttl and timeout cannot be negative", b.Name)
		}
	}
	return nil
}

func (c Config) validateRepos() error {
	if len(c.Repos) == 0 {
		return fmt.Errorf("at least one repo is required under repos:")
	}
	names := make(map[string]bool, len(c.Repos))
	tags := make(map[string]string, len(c.Repos))
	for i, r := range c.Repos {
		if !validRepo(r.Name) {
			return fmt.Errorf("repo %d: name %q must be owner/name", i+1, r.Name)
		}
		if names[strings.ToLower(r.Name)] {
			return fmt.Errorf("repo %s is listed twice", r.Name)
		}
		names[strings.ToLower(r.Name)] = true
		tag := r.Tag()
		if strings.IndexFunc(tag, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) >= 0 {
			return fmt.Errorf("repo %s: label %q cannot contain spaces", r.Name, tag)
		}
		if other, ok := tags[strings.ToLower(tag)]; ok {
			return fmt.Errorf("repos %s and %s are both labelled %q; give one a label", other, r.Name, tag)
		}
		tags[strings.ToLower(tag)] = r.Name
	}
	return nil
}

// repoTagged ignores case, like GitHub does for the names behind the labels.
func (c Config) repoTagged(tag string) (Repo, bool) {
	for _, r := range c.Repos {
		if strings.EqualFold(r.Tag(), tag) {
			return r, true
		}
	}
	return Repo{}, false
}

// RuleRepos is the repos a rule searches: the ones it lists, or all of them.
func (c Config) RuleRepos(r Rule) []Repo {
	if len(r.Repos) == 0 {
		return c.Repos
	}
	repos := make([]Repo, 0, len(r.Repos))
	for _, tag := range r.Repos {
		if repo, ok := c.repoTagged(tag); ok {
			repos = append(repos, repo)
		}
	}
	return repos
}

func queryRepos(query string) []string {
	var repos []string
	for _, field := range strings.Fields(query) {
		if repo, ok := strings.CutPrefix(field, "repo:"); ok {
			repos = append(repos, repo)
		}
	}
	return repos
}

// SearchQuery scopes a rule to its repos and to open PRs. Rules only carry the
// part that distinguishes them. A rule over several repos is still one search,
// so its limit is shared between them.
func (c Config) SearchQuery(r Rule) string {
	var b strings.Builder
	for _, repo := range c.RuleRepos(r) {
		b.WriteString("repo:" + repo.Name + " ")
	}
	return b.String() + "is:pr is:open " + r.Query
}

func (r Rule) PageSize() int {
	if r.Limit == 0 {
		return 20
	}
	return r.Limit
}
