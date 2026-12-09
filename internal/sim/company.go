// Package sim generates a believable company: a tree of units, a few hundred people with roles, and the seats they
// hold. The same seed always gives the same company, so tests, demos and screenshots agree.
//
// Seat prices here are simulation settings, not claims about any vendor's current price list.
package sim

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"
)

// Config is everything that shapes the company.
type Config struct {
	Seed   uint64
	Slug   string
	Name   string
	Domain string
	People int
	// Tools the company has turned on, by tool id.
	Tools []string
	// SeatCents is the monthly seat price per tool id. Tools without an entry are usage-priced and have no seats.
	SeatCents map[string]int
	// SeatShare is the share of active people who hold a seat of each tool.
	SeatShare map[string]float64
	// LeaverShare is the share of people who have left and no longer count.
	LeaverShare float64
	// AsOf is "today" for the company: hire dates go back from it.
	AsOf time.Time
}

// DefaultConfig is the demo company used in the design: 312 people, 4 departments, 12 teams.
func DefaultConfig() Config {
	return Config{
		Seed:        1,
		Slug:        "kestrel-labs",
		Name:        "Kestrel Labs",
		Domain:      "kestrel.example",
		People:      312,
		Tools:       []string{"claude_code", "cursor", "codex", "github_copilot", "api_keys"},
		SeatCents:   map[string]int{"cursor": 4000, "github_copilot": 3900},
		SeatShare:   map[string]float64{"cursor": 0.55, "github_copilot": 0.45},
		LeaverShare: 0.03,
		AsOf:        time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
	}
}

// UnitSpec is a unit to create. Keys are local names; the database assigns real ids.
type UnitSpec struct {
	Key        string
	ParentKey  string // empty for the company
	Name       string
	Kind       string
	CostCenter string // empty when the unit inherits
}

// RoleSpec is a role a person holds. ScopeKey is empty for organization-wide roles.
type RoleSpec struct {
	Role     string
	ScopeKey string
}

// PersonSpec is a member to create. People are listed so that a manager always comes before their reports.
type PersonSpec struct {
	Key        string
	Email      string
	Name       string
	UnitKey    string
	ManagerKey string
	Roles      []RoleSpec
	StartedOn  time.Time
	EndedOn    *time.Time // set for people who have left
}

// SeatSpec is a seat to open. To is set when the seat has ended.
type SeatSpec struct {
	PersonKey string
	Tool      string
	Cents     int
	From      time.Time
	To        *time.Time
}

// Company is the generated result.
type Company struct {
	Config Config
	Units  []UnitSpec
	People []PersonSpec
	Seats  []SeatSpec
}

type teamSpec struct {
	key, name, dept string
	weight          int
}

// The departments and teams, with their relative sizes.
var (
	departments = []struct{ key, name, costCenter string }{
		{"core", "Core", "CC-100"},
		{"product", "Product", "CC-200"},
		{"data-ml", "Data and ML", "CC-300"},
		{"apps", "Apps", "CC-400"},
	}
	teams = []teamSpec{
		{"platform", "Platform", "core", 40},
		{"infra", "Infrastructure", "core", 26},
		{"security", "Security", "core", 16},
		{"devex", "Developer Experience", "core", 20},
		{"payments", "Payments", "product", 28},
		{"growth", "Growth", "product", 22},
		{"search", "Search", "product", 24},
		{"data", "Data", "data-ml", 38},
		{"ml", "ML", "data-ml", 36},
		{"mobile", "Mobile", "apps", 32},
		{"design-systems", "Design Systems", "apps", 14},
		{"support-tools", "Support Tools", "apps", 16},
	}
	firstNames = []string{"Ava", "Liam", "Maya", "Noah", "Zoe", "Ethan", "Priya", "Mateo", "Hana", "Omar", "Lucia", "Kenji",
		"Sofia", "Daniel", "Amara", "Leo", "Nina", "Arjun", "Chloe", "Felix", "Yuna", "Samuel", "Isla", "Diego", "Mei", "Jonah",
		"Elena", "Ravi", "Grace", "Tomas", "Aisha", "Kai", "Lena", "Marcus", "Sara", "Ibrahim", "Clara", "Hugo", "Riya", "Owen"}
	lastNames = []string{"Chen", "Patel", "Kim", "Garcia", "Nguyen", "Okafor", "Rossi", "Silva", "Tanaka", "Muller", "Haddad",
		"Novak", "Jensen", "Lopez", "Ito", "Cohen", "Murphy", "Singh", "Ahmed", "Larsen", "Moreau", "Santos", "Weber", "Ali",
		"Kowalski", "Brennan", "Duarte", "Fischer", "Hughes", "Iyer"}
)

const (
	executives = 1 // the owner
	financeN   = 2
	adminN     = 2
	minTeam    = 3
)

// Generate builds the company for a configuration.
func Generate(cfg Config) (Company, error) {
	rootPeople := executives + financeN + adminN
	headPeople := len(departments)
	teamPeople := cfg.People - rootPeople - headPeople
	if teamPeople < len(teams)*minTeam {
		return Company{}, fmt.Errorf("sim: %d people is too few for %d teams (need at least %d)",
			cfg.People, len(teams), rootPeople+headPeople+len(teams)*minTeam)
	}
	if cfg.Domain == "" || cfg.Slug == "" {
		return Company{}, fmt.Errorf("sim: slug and domain are required")
	}
	// A seeded generator on purpose: the same seed must give the same company. Nothing here is a secret.
	rng := rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x9e3779b97f4a7c15)) // #nosec G404
	c := Company{Config: cfg}

	// Units.
	c.Units = append(c.Units, UnitSpec{Key: "company", Name: cfg.Name, Kind: "company"})
	for _, d := range departments {
		c.Units = append(c.Units, UnitSpec{Key: d.key, ParentKey: "company", Name: d.name, Kind: "department", CostCenter: d.costCenter})
	}
	for _, t := range teams {
		c.Units = append(c.Units, UnitSpec{Key: t.key, ParentKey: t.dept, Name: t.name, Kind: "team"})
	}

	sizes := teamSizes(teamPeople)
	names := newNamer(rng, cfg.Domain)
	add := func(unit, manager string, roles []RoleSpec, senior bool) string {
		name, email := names.next()
		key := fmt.Sprintf("p%03d", len(c.People)+1)
		years := 0.3 + rng.Float64()*3.7
		if senior {
			years = 3 + rng.Float64()*5
		}
		start := cfg.AsOf.AddDate(0, 0, -int(years*365))
		c.People = append(c.People, PersonSpec{Key: key, Email: email, Name: name, UnitKey: unit, ManagerKey: manager,
			Roles: roles, StartedOn: start})
		return key
	}

	owner := add("company", "", []RoleSpec{{Role: "owner"}}, true)
	for i := 0; i < financeN; i++ {
		add("company", owner, []RoleSpec{{Role: "finance"}}, true)
	}
	for i := 0; i < adminN; i++ {
		add("company", owner, []RoleSpec{{Role: "admin"}}, true)
	}
	heads := map[string]string{}
	for _, d := range departments {
		heads[d.key] = add(d.key, owner, []RoleSpec{{Role: "manager", ScopeKey: d.key}}, true)
	}
	for i, t := range teams {
		lead := add(t.key, heads[t.dept], []RoleSpec{{Role: "manager", ScopeKey: t.key}}, true)
		for j := 1; j < sizes[i]; j++ {
			add(t.key, lead, nil, false)
		}
	}

	// Leavers: ordinary people only, never anyone who holds a role.
	var candidates []int
	for i, p := range c.People {
		if len(p.Roles) == 0 {
			candidates = append(candidates, i)
		}
	}
	leavers := int(float64(cfg.People) * cfg.LeaverShare)
	rng.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
	for _, idx := range candidates[:min(leavers, len(candidates))] {
		p := &c.People[idx]
		span := int(cfg.AsOf.Sub(p.StartedOn).Hours()/24) - 30
		if span < 1 {
			continue
		}
		end := p.StartedOn.AddDate(0, 0, 30+rng.IntN(span))
		p.EndedOn = &end
	}

	// Seats, tool by tool in a fixed order.
	tools := append([]string(nil), cfg.Tools...)
	sort.Strings(tools)
	for _, tool := range tools {
		cents, priced := cfg.SeatCents[tool]
		if !priced {
			continue
		}
		share := cfg.SeatShare[tool]
		for _, p := range c.People {
			if rng.Float64() >= share {
				continue
			}
			from := p.StartedOn.AddDate(0, 0, rng.IntN(20))
			if from.After(cfg.AsOf) {
				from = cfg.AsOf
			}
			c.Seats = append(c.Seats, SeatSpec{PersonKey: p.Key, Tool: tool, Cents: cents, From: from, To: p.EndedOn})
		}
	}
	return c, nil
}

// teamSizes splits total people over the teams in proportion to their weights, every team getting at least minTeam,
// by largest remainder so the sizes sum to total exactly.
func teamSizes(total int) []int {
	weights := 0
	for _, t := range teams {
		weights += t.weight
	}
	sizes := make([]int, len(teams))
	type rem struct {
		idx  int
		frac float64
	}
	var rems []rem
	left := total
	for i, t := range teams {
		exact := float64(total) * float64(t.weight) / float64(weights)
		sizes[i] = max(minTeam, int(exact))
		left -= sizes[i]
		rems = append(rems, rem{i, exact - float64(int(exact))})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].frac > rems[b].frac })
	for k := 0; left != 0; k++ {
		i := rems[k%len(rems)].idx
		if left > 0 {
			sizes[i]++
			left--
		} else if sizes[i] > minTeam {
			sizes[i]--
			left++
		}
	}
	return sizes
}

// namer hands out names that look like people and emails that never repeat.
type namer struct {
	order  []int
	i      int
	domain string
	used   map[string]int
}

func newNamer(rng *rand.Rand, domain string) *namer {
	order := rng.Perm(len(firstNames) * len(lastNames))
	return &namer{order: order, domain: domain, used: map[string]int{}}
}

func (n *namer) next() (name, email string) {
	pair := n.order[n.i%len(n.order)]
	n.i++
	first, last := firstNames[pair%len(firstNames)], lastNames[pair/len(firstNames)]
	local := strings.ToLower(first + "." + last)
	n.used[local]++
	if n.used[local] > 1 {
		local = fmt.Sprintf("%s%d", local, n.used[local])
	}
	return first + " " + last, local + "@" + n.domain
}
