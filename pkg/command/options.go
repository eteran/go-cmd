package command

type Option func(cmd *Cmd)

func WithHistory(filename string) func(cmd *Cmd) {
	return func(cmd *Cmd) {
		cmd.historyFile = filename
	}
}

func WithPrompt(prompt string) func(cmd *Cmd) {
	return func(cmd *Cmd) {
		cmd.prompt = prompt
	}
}
