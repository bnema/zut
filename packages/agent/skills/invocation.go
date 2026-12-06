package skills

import (
	"fmt"
	"path/filepath"
	"strings"
)

// InvocationPrompt expands a user-invoked skill into a prompt that includes
// its complete instructions. Arguments are appended as the request to perform.
func InvocationPrompt(skill *Skill, args string) string {
	if skill == nil {
		return ""
	}

	var sb strings.Builder
	sb.WriteString(invocationLead)
	fmt.Fprintf(&sb, "%s%s\n\n", invocationNamePrefix, skill.Name)
	if desc := strings.TrimSpace(skill.Description); desc != "" {
		sb.WriteString(desc)
		sb.WriteString("\n\n")
	}
	if skill.Path != "" {
		fmt.Fprintf(&sb, "Skill directory: %s\n\n", filepath.Dir(skill.Path))
	}
	sb.WriteString("---\n\n")
	sb.WriteString(strings.TrimSpace(skill.Body))
	if args = strings.TrimSpace(args); args != "" {
		sb.WriteString("\n\n---\n\nUser request:\n")
		sb.WriteString(args)
	}
	return sb.String()
}

// invocationLead and invocationNamePrefix open every prompt built by
// InvocationPrompt. InvokedSkillNames reads them back to learn which skills a
// prompt carries.
const (
	invocationLead       = "Use the following skill for this request. Follow its instructions.\n\n"
	invocationNamePrefix = "# Skill: "
)

// InvokedSkillName returns the skill a prompt built by InvocationPrompt
// expands, or "". Only the header at the very start is read, so neither the
// skill body nor the user's request can name another skill.
func InvokedSkillName(prompt string) string {
	rest, ok := strings.CutPrefix(prompt, invocationLead+invocationNamePrefix)
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, "\n")
	return strings.TrimSpace(name)
}
