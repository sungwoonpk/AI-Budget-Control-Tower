package sim_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/sim"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

func TestSameSeedSameCompany(t *testing.T) {
	a, err := sim.Generate(sim.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := sim.Generate(sim.DefaultConfig())
	if !reflect.DeepEqual(a, b) {
		t.Error("two runs with one seed differ")
	}
	other := sim.DefaultConfig()
	other.Seed = 2
	c, _ := sim.Generate(other)
	if reflect.DeepEqual(a.People, c.People) {
		t.Error("a different seed gave the same people")
	}
}

func TestCompanyShape(t *testing.T) {
	c, err := sim.Generate(sim.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.People) != 312 {
		t.Errorf("%d people, want 312", len(c.People))
	}
	var departments, teams int
	units := map[string]sim.UnitSpec{}
	for _, u := range c.Units {
		units[u.Key] = u
		switch u.Kind {
		case "department":
			departments++
		case "team":
			teams++
		}
	}
	if departments != 4 || teams != 12 {
		t.Errorf("%d departments and %d teams, want 4 and 12", departments, teams)
	}

	seen := map[string]bool{}
	emails := map[string]bool{}
	roles := map[string]int{}
	perTeam := map[string]int{}
	for _, p := range c.People {
		if emails[p.Email] || p.Email != strings.ToLower(p.Email) {
			t.Errorf("email %q repeats or has capitals", p.Email)
		}
		emails[p.Email] = true
		if _, ok := units[p.UnitKey]; !ok {
			t.Errorf("%s is in unknown unit %q", p.Key, p.UnitKey)
		}
		if p.ManagerKey != "" && !seen[p.ManagerKey] {
			t.Errorf("%s comes before their manager %s", p.Key, p.ManagerKey)
		}
		seen[p.Key] = true
		for _, r := range p.Roles {
			roles[r.Role]++
		}
		if units[p.UnitKey].Kind == "team" {
			perTeam[p.UnitKey]++
		}
		if p.EndedOn != nil && len(p.Roles) > 0 {
			t.Errorf("%s holds a role and has left", p.Key)
		}
		if p.EndedOn != nil && p.EndedOn.Before(p.StartedOn) {
			t.Errorf("%s left before starting", p.Key)
		}
	}
	if roles["owner"] != 1 || roles["finance"] != 2 || roles["admin"] != 2 || roles["manager"] != 4+12 {
		t.Errorf("roles: %v", roles)
	}
	for team, n := range perTeam {
		if n < 3 {
			t.Errorf("team %s has %d people", team, n)
		}
	}
	// Platform is the biggest team in the design, Design Systems the smallest.
	if perTeam["platform"] <= perTeam["design-systems"] {
		t.Errorf("platform %d should be larger than design systems %d", perTeam["platform"], perTeam["design-systems"])
	}

	open := map[string]int{}
	for _, s := range c.Seats {
		if s.Cents <= 0 {
			t.Errorf("seat with price %d", s.Cents)
		}
		if s.To != nil && s.To.Before(s.From) {
			t.Errorf("seat ends before it starts: %+v", s)
		}
		if s.To == nil {
			open[s.Tool]++
		}
	}
	if open["cursor"] < 120 || open["cursor"] > 220 {
		t.Errorf("%d open cursor seats, expected roughly 55%% of 312", open["cursor"])
	}
	if open["claude_code"] != 0 {
		t.Error("claude_code is usage priced and should have no seats")
	}
}

func TestSmallAndInvalidCompanies(t *testing.T) {
	cfg := sim.DefaultConfig()
	cfg.People = 60
	c, err := sim.Generate(cfg)
	if err != nil || len(c.People) != 60 {
		t.Fatalf("60 people: %d, %v", len(c.People), err)
	}
	cfg.People = 10
	if _, err := sim.Generate(cfg); err == nil {
		t.Error("10 people should be too few")
	}
	for _, n := range []int{45, 100, 313, 1000, 2000} {
		cfg.People = n
		c, err := sim.Generate(cfg)
		if err != nil || len(c.People) != n {
			t.Errorf("%d people: got %d, %v", n, len(c.People), err)
		}
	}
}

func TestLoadWritesTheWholeCompany(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	c, err := sim.Generate(sim.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	o, err := sim.Load(ctx, d, c)
	if err != nil {
		t.Fatal(err)
	}
	err = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
		_, total, err := org.ListMembers(ctx, tx, org.MemberFilter{Limit: 1})
		if err != nil {
			return err
		}
		if total != 312 {
			t.Errorf("%d members stored, want 312", total)
		}
		_, active, _ := org.ListMembers(ctx, tx, org.MemberFilter{Status: "active", Limit: 1})
		if active >= total || active < 290 {
			t.Errorf("%d active of %d: leavers not applied", active, total)
		}
		units, err := org.ListUnits(ctx, tx)
		if err != nil || len(units) != 17 {
			t.Errorf("%d units, %v", len(units), err)
		}
		seats, err := org.ListSeats(ctx, tx, "")
		if err != nil || len(seats) != len(c.Seats) {
			t.Errorf("%d seats stored, %d generated, %v", len(seats), len(c.Seats), err)
		}
		bad, err := audit.Verify(ctx, tx, o.ID)
		if err != nil || bad != nil {
			t.Errorf("audit chain after the load: %v, %v", bad, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Loading the same slug twice is refused and leaves the first company alone.
	if _, err := sim.Load(ctx, d, c); err == nil {
		t.Error("a second load of the same organization was accepted")
	}
}
