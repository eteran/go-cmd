package command

type Hint struct {
	HintString string
	Color      int
	Bold       bool
}

type HintFunc func(string) *Hint
