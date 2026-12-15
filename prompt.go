package runn

import "github.com/Songmu/prompter"

// promptOrDefault prompts as p.Prompt does, but returns p.Default when the answer cannot be read.
// WHY not p.Prompt. Since Songmu/prompter v1.0.0 it returns an empty string on EOF or a read error,
// where v0.5.1, which runn used before, returned the default.
func promptOrDefault(p *prompter.Prompter) string {
	answer, err := p.PromptWithError()
	if err != nil {
		return p.Default
	}
	return answer
}
