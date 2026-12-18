package opencodeconsole

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/sync/errgroup"
)

// Usage is the selected Console workspace's allowance and spend limits.
type Usage struct {
	Workspace workspaceUsage   `json:"workspace"`
	Go        *goAllowance     `json:"go,omitempty"`
	Budgets   []map[string]any `json:"budgets"`
}

type workspaceUsage struct {
	ID       string  `json:"id"`
	Name     *string `json:"name,omitempty"`
	UsageURL string  `json:"usageURL"`
}

type goAllowance struct {
	Rolling meter `json:"rolling"`
	Weekly  meter `json:"weekly"`
	Monthly meter `json:"monthly"`
}

type meter struct {
	Percent  float64 `json:"percent"`
	Limited  bool    `json:"limited"`
	ResetsAt int64   `json:"resetsAt"`
}

type consoleMeter struct {
	Status   string
	Percent  *float64
	ResetsAt *time.Time
}

func (source consoleMeter) project() (meter, error) {
	if source.Percent == nil || source.ResetsAt == nil || (source.Status != "ok" && source.Status != "rate-limited") {
		return meter{}, errors.New("invalid Go usage window")
	}
	if *source.Percent < 0 || *source.Percent > 100 {
		return meter{}, errors.New("invalid OpenCode Go usage percent")
	}
	return meter{Percent: *source.Percent, Limited: source.Status == "rate-limited", ResetsAt: source.ResetsAt.UnixMilli()}, nil
}

type consoleBudget struct {
	RuleID                     *string
	LimitDollars, SpentDollars *float64
	Scope, Per, Coverage       string
	Models                     []consoleBudgetModel
	Vendors                    []consoleVendor
	InputPriceAtLeast          *float64
	Picked, Shared             *bool
	ResetsAt                   *time.Time
}

type consoleBudgetModel struct {
	ProviderID, ModelID, Name *string
	SpentDollars              *float64
}

type consoleVendor struct {
	ID, Name *string
}

func (source consoleBudget) project() (map[string]any, error) {
	if source.RuleID == nil || source.LimitDollars == nil || source.SpentDollars == nil ||
		(source.Scope != "each" && source.Scope != "combined") ||
		(source.Per != "model" && source.Per != "set") ||
		(source.Coverage != "all" && source.Coverage != "models") ||
		source.Models == nil || source.Vendors == nil || source.Picked == nil || source.Shared == nil || source.ResetsAt == nil {
		return nil, errors.New("invalid Console budget")
	}
	models := make([]map[string]any, 0, len(source.Models))
	for _, model := range source.Models {
		if model.ProviderID == nil || model.ModelID == nil || model.Name == nil {
			return nil, errors.New("invalid Console budget model")
		}
		item := map[string]any{"providerID": *model.ProviderID, "modelID": *model.ModelID, "name": *model.Name}
		if model.SpentDollars != nil {
			item["spent"] = *model.SpentDollars
		}
		models = append(models, item)
	}
	vendors := make([]string, 0, len(source.Vendors))
	for _, vendor := range source.Vendors {
		if vendor.ID == nil || vendor.Name == nil {
			return nil, errors.New("invalid Console budget vendor")
		}
		vendors = append(vendors, *vendor.Name)
	}
	result := map[string]any{
		"id": *source.RuleID, "limit": *source.LimitDollars, "spent": *source.SpentDollars,
		"scope": source.Scope, "per": source.Per, "coverage": source.Coverage, "models": models,
		"vendors": vendors, "picked": *source.Picked, "shared": *source.Shared, "resetsAt": source.ResetsAt.UnixMilli(),
	}
	if source.InputPriceAtLeast != nil {
		result["inputPriceAtLeast"] = *source.InputPriceAtLeast
	}
	return result, nil
}

// Usage reads the two meters in parallel and treats forbidden meters as absent.
func (c Credential) Usage(ctx context.Context) (*Usage, error) {
	orgID, ok := c.Metadata["orgID"].(string)
	if (c.Type != "key" && c.Type != "oauth") || !ok {
		return nil, nil
	}
	server, err := c.server()
	if err != nil {
		return nil, err
	}
	base, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	origin := base.Scheme + "://" + base.Host
	info := &Usage{
		Workspace: workspaceUsage{ID: orgID, UsageURL: server + "/" + orgID + "/activity/overview"},
		Budgets:   []map[string]any{},
	}
	if name, ok := c.Metadata["orgName"].(string); ok {
		info.Workspace.Name = &name
	}
	timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	group, groupCtx := errgroup.WithContext(timeout)
	group.Go(func() error {
		return c.readBudgets(groupCtx, server, info)
	})
	group.Go(func() error {
		return c.readAllowance(groupCtx, origin, info)
	})
	if err := group.Wait(); err != nil {
		if errors.Is(timeout.Err(), context.DeadlineExceeded) {
			return nil, errors.New("OpenCode Console usage limits timed out")
		}
		return nil, err
	}
	return info, nil
}

func (c Credential) readBudgets(ctx context.Context, server string, output *Usage) error {
	var rows []consoleBudget
	present, err := c.readLimit(ctx, server+"/api/policies/current-budgets", "X-Org-Id", &rows)
	if err == nil && present {
		if rows == nil {
			err = errors.New("invalid Console budget list")
		}
		for _, row := range rows {
			budget, projectErr := row.project()
			if projectErr != nil {
				err = projectErr
				break
			}
			output.Budgets = append(output.Budgets, budget)
		}
	}
	if err != nil {
		return fmt.Errorf("OpenCode Console budgets are unavailable: %w", err)
	}
	return nil
}

func (c Credential) readAllowance(ctx context.Context, origin string, output *Usage) error {
	var response struct {
		Usage struct{ Rolling, Weekly, Monthly consoleMeter }
	}
	present, err := c.readLimit(ctx, origin+"/zen/go/v1/usage", "X-Opencode-Org-Id", &response)
	if err == nil && present {
		result := &goAllowance{}
		for _, row := range []struct {
			source consoleMeter
			dest   *meter
		}{
			{response.Usage.Rolling, &result.Rolling},
			{response.Usage.Weekly, &result.Weekly},
			{response.Usage.Monthly, &result.Monthly},
		} {
			*row.dest, err = row.source.project()
			if err != nil {
				break
			}
		}
		output.Go = result
	}
	if err != nil {
		return fmt.Errorf("OpenCode Go usage is unavailable: %w", err)
	}
	return nil
}

func (c Credential) readLimit(ctx context.Context, endpoint, header string, value any) (bool, error) {
	response, err := c.get(ctx, endpoint, header)
	if err != nil {
		return false, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusForbidden {
		return false, nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return false, statusError(response)
	}
	return true, decodeJSON(response, value)
}
