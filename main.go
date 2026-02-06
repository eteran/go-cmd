package main

import (
	"context"
	"errors"
	"fmt"
	"go-cmd/pkg/command"
	"os"
	"regexp"
	"strings"
)

func main() {

	cmd, err := command.New(os.Stdin, os.Stdout, command.WithHistory("history.txt"))
	if err != nil {
		panic(err)
	}

	cmd.SetHintsCallback(func(buf string) *command.Hint {

		{
			str := "git add remote <name> <url>"
			if strings.HasPrefix(str, buf) {
				return &command.Hint{
					HintString: str[len(buf):],
					Color:      95,
				}
			}
		}

		{
			regex := regexp.MustCompile("^git[ ]+add[ ]+remote[ ]+[A-Za-z0-9_]+$")
			if regex.MatchString(buf) {
				return &command.Hint{
					HintString: " <url>",
					Color:      95,
				}
			}
		}

		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())

	cmd.RegisterCommand("test", func(ctx context.Context, cmd *command.Cmd, argv []string) {
		fmt.Printf("Hello World!\n")
		for _, arg := range argv {
			fmt.Printf("\t%s\n", arg)
		}
	})

	cmd.RegisterCommand("clear", func(ctx context.Context, cmd *command.Cmd, argv []string) {
		cmd.ClearScreen()
	})

	cmd.RegisterCommand("exit", func(ctx context.Context, cmd *command.Cmd, argv []string) {
		cancel()
	})

	if err := cmd.Run(ctx); err != nil {
		switch {
		case errors.Is(err, command.ErrInterrupted):
		case errors.Is(err, command.ErrEOF):
		default:
			panic(err)
		}
	}
}
