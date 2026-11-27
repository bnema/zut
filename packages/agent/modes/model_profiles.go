package modes

func modelProfileDescription(p QuickModelShortcut) string {
	level := p.Reasoning
	if level == "" {
		level = "off"
	}
	fast := "off"
	if p.FastMode {
		fast = "on"
	}
	return p.Provider + " / " + p.Model + " (reasoning: " + level + ", fast: " + fast + ")"
}
