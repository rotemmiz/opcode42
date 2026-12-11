package tui

// promptModel is the provider/model a submitted prompt targets.
type promptModel struct {
	Provider string
	Model    string
	Variant  string // model variant id (plan 08b §7); "" / "default" = no variant
}

func (p promptModel) ok() bool { return p.Provider != "" && p.Model != "" }

func (p promptModel) label() string {
	if !p.ok() {
		return "no model"
	}
	l := p.Provider + "/" + p.Model
	if v := p.effectiveVariant(); v != "" {
		l += " (" + v + ")"
	}
	return l
}

// effectiveVariant is the variant to send on the wire ("" when none/"default").
func (p promptModel) effectiveVariant() string {
	if p.Variant == "default" {
		return ""
	}
	return p.Variant
}
