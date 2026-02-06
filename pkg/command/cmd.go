package command

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/pkg/term/termios"
	"golang.org/x/exp/slices"
	"golang.org/x/sys/unix"
)

var (
	ErrInterrupted = errors.New("interrupted")
	ErrEOF         = errors.New("end of file")
)

type Cmd struct {
	rawMode      bool
	in           *os.File
	out          *os.File
	completeKey  KeyAction
	commands     map[string]CommandFunc
	hintsHandler HintFunc
	history      []string
	historyFile  string
	oldTermios   unix.Termios // In order to restore at exit.
	prompt       string
}

type CommandFunc func(context.Context, *Cmd, []string)

// The State structure represents the state during line editing.
// We pass this state to functions implementing specific editing functionalities.
type State struct {
	Buf          string // Edited line buffer.
	Pos          int    // Current cursor position.
	OldPos       int    // Previous refresh cursor position.
	Cols         int    // Number of columns in terminal.
	HistoryIndex int    // The history index we are currently editing.
	MaskMode     bool
}

type Direction int

const (
	Next Direction = iota
	Prev
)

type KeyAction int

const (
	KeyNull   KeyAction = 0  // NUL
	CtrlA     KeyAction = 1  // Ctrl+a
	CtrlB     KeyAction = 2  // Ctrl-b
	CtrlC     KeyAction = 3  // Ctrl-c
	CtrlD     KeyAction = 4  // Ctrl-d
	CtrlE     KeyAction = 5  // Ctrl-e
	CtrlF     KeyAction = 6  // Ctrl-f
	CtrlH     KeyAction = 8  // Ctrl-h
	Tab       KeyAction = 9  // Tab
	LineFeed  KeyAction = 10 // Ctrl+Enter
	CtrlK     KeyAction = 11 // Ctrl+k
	CtrlL     KeyAction = 12 // Ctrl+l
	Enter     KeyAction = 13 // Enter
	CtrlN     KeyAction = 14 // Ctrl-n
	CtrlP     KeyAction = 16 // Ctrl-p
	CtrlT     KeyAction = 20 // Ctrl-t
	CtrlU     KeyAction = 21 // Ctrl+u
	CtrlW     KeyAction = 23 // Ctrl+w
	CtrlZ     KeyAction = 26
	Escape    KeyAction = 27  // Escape
	Backspace KeyAction = 127 // Backspace
)

// isAtty return true if the file descriptor is terminal.
func isAtty(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), unix.TCGETS)
	return err == nil
}

func isUnsupportedTerm() bool {

	term := os.Getenv("TERM")
	if term == "" {
		return false
	}

	unsupported_terms := []string{"dumb", "cons25", "emacs"}
	return slices.ContainsFunc(unsupported_terms, func(s string) bool {
		return strings.ToLower(s) == term
	})
}

// Beep, plays a sound, typically for use during failed completion requests
func (cmd *Cmd) Beep() {
	cmd.out.WriteString("\a")
}

// Clear the screen. Used to handle ctrl+l
func (cmd *Cmd) ClearScreen() {
	cmd.out.WriteString("\x1b[H\x1b[2J")
}

func parseCommand(cmdline string) []string {

	var args []string
	var arg string

	braceCount := 0
	inQuotes := false

	i := 0
	for i != len(cmdline) {
		ch := rune(cmdline[i])
		switch {
		case !inQuotes && unicode.IsSpace(ch):

			// Close the argument and copy it
			args = append(args, arg)
			arg = ""

			// skip the remaining spaces
			for i != len(cmdline) {
				i++
				ch := rune(cmdline[i])
				if !unicode.IsSpace(ch) {
					break
				}
			}

			// Start with a new argument
			braceCount = 0
		case !inQuotes && ch == '#':
			for i != len(cmdline) {
				i++
			}
		case ch == '\\':
			arg = arg + string(ch)
			i++
			braceCount++
		case ch == '"':
			if (braceCount & 1) == 0 {
				// Preceded by an even number of '\', this is half that number of '\',
				// plus a quote which we erase.
				arg = arg[:len(arg)-(braceCount/2)]
				inQuotes = !inQuotes
			} else {
				// Preceded by an odd number of '\', this is half that number of '\' followed by a '"'
				arg = arg[:len(arg)-(braceCount/2+1)]
				arg += "\""
			}

			i++
			braceCount = 0
		default:
			arg = arg + string(ch)
			i++
			braceCount = 0
		}
	}

	if arg != "" {
		args = append(args, arg)
	}

	return args
}

func parseLine(line string) ([]string, string) {

	line = strings.TrimSpace(line)
	if line == "" {
		return nil, ""
	}

	args := parseCommand(line)
	if len(args) == 0 {
		return nil, ""
	}

	return args, line
}

func New(inFile *os.File, outFile *os.File, options ...Option) (*Cmd, error) {

	cmd := &Cmd{
		in:          inFile,
		out:         outFile,
		completeKey: Tab,
		commands:    make(map[string]CommandFunc),
		prompt:      "(Cmd) ",
	}

	for _, option := range options {
		option(cmd)
	}

	return cmd, nil
}

func (cmd *Cmd) addHistoryEntry(line string) bool {

	// Don't add duplicated lines.
	if len(cmd.history) != 0 && cmd.history[len(cmd.history)-1] == line {
		return false
	}

	cmd.history = append(cmd.history, line)
	return true
}

func (cmd *Cmd) loadHistory() error {
	if cmd.historyFile != "" {
		file, err := os.Open(cmd.historyFile)
		if err != nil {
			return err
		}
		defer file.Close()

		scanner := bufio.NewScanner(file)
		scanner.Split(bufio.ScanLines)
		for scanner.Scan() {
			cmd.addHistoryEntry(scanner.Text())
		}

		if err := scanner.Err(); err != nil {
			return err
		}
	}

	return nil
}

func (cmd *Cmd) saveHistory() error {
	if cmd.historyFile != "" {
		file, err := os.Create(cmd.historyFile)
		if err != nil {
			return err
		}
		defer file.Close()

		for _, line := range cmd.history {
			file.WriteString(line)
			file.WriteString("\n")
		}
	}

	return nil

}

func (cmd *Cmd) readLineNoTTY() (string, error) {

	scanner := bufio.NewScanner(cmd.in)
	scanner.Split(bufio.ScanLines)
	if scanner.Scan() {
		return scanner.Text(), nil
	}

	return "", nil
}

func (cmd *Cmd) oneCmd(ctx context.Context, str string) {
	argv, line := parseLine(str)
	if line == "" {
		return
	}

	cmd.addHistoryEntry(line)

	// separate check because we want to allow comments in the history
	if argv == nil {
		return
	}

	command, exists := cmd.commands[argv[0]]
	if !exists {
		cmd.defaultHandler(line)
	} else {
		command(ctx, cmd, argv)
	}
}

func (cmd *Cmd) defaultHandler(line string) {
	cmd.out.WriteString("*** Unknown command: ")
	cmd.out.WriteString(line)
	cmd.out.WriteString("\n")
}

func (cmd *Cmd) enableRawMode(fd uintptr) error {
	if cmd.rawMode {
		return nil
	}

	prev := unix.Termios{}
	if err := termios.Tcgetattr(fd, &prev); err != nil {
		return err
	}

	termios.Cfmakeraw(&prev)
	if err := termios.Tcsetattr(fd, termios.TCIOFLUSH, &prev); err != nil {
		return err
	}

	cmd.rawMode = true
	return nil
}

func (cmd *Cmd) disableRawMode(fd uintptr) error {

	if !cmd.rawMode {
		return nil
	}

	cmd.rawMode = false
	return termios.Tcsetattr(fd, termios.TCIOFLUSH, &cmd.oldTermios)
}

func (cmd *Cmd) getColumns() int {

	ws, err := unix.IoctlGetWinsize(int(cmd.in.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 {
		return 80
	} else {
		return int(ws.Col)
	}
}

func (cmd *Cmd) refreshShowHints(state *State, promptLen int) string {

	sb := &strings.Builder{}
	if cmd.hintsHandler != nil && promptLen+len(state.Buf) < state.Cols {
		if hint := cmd.hintsHandler(state.Buf); hint != nil {
			if hint.Bold && hint.Color == -1 {
				hint.Color = 37
			}

			if hint.Color != -1 || hint.Bold {
				bold := 0
				if hint.Bold {
					bold = 1
				}
				fmt.Fprintf(sb, "\033[%d;%d;49m", bold, hint.Color)
			}

			sb.WriteString(hint.HintString)
			if hint.Color != -1 || hint.Bold {
				sb.WriteString("\033[0m")
			}

		}
	}

	return sb.String()
}

// Rewrite the currently edited line accordingly to the buffer content,
// cursor position, and number of columns of the terminal.
func (cmd *Cmd) refreshLine(state *State) error {

	promptLen := len(cmd.prompt)
	pos := state.Pos
	buffer := state.Buf[:]

	for promptLen+pos >= state.Cols {
		buffer = buffer[1:]
		pos--
	}

	for promptLen+len(buffer) > state.Cols {
		buffer = buffer[:len(buffer)-1]
	}

	ab := &strings.Builder{}

	// Cursor to left edge
	ab.WriteRune('\r')

	// Write the prompt and the current buffer content
	ab.WriteString(cmd.prompt)

	if state.MaskMode {
		ab.WriteString(strings.Repeat("*", len(buffer)))
	} else {
		ab.WriteString(buffer)
	}

	// Show hits if any.
	hint := cmd.refreshShowHints(state, promptLen)
	if hint != "" {
		ab.WriteString(hint)
	}

	// Erase to right
	ab.WriteString("\x1b[0K")

	// Move cursor to original position.
	fmt.Fprintf(ab, "\r\x1b[%dC", (pos + promptLen))

	cmd.out.WriteString(ab.String())
	return nil
}

func (cmd *Cmd) editBackspace(state *State) error {
	if state.Pos > 0 && len(state.Buf) != 0 {
		state.Pos--
		state.Buf = state.Buf[0:state.Pos] + state.Buf[state.Pos+1:]
		cmd.refreshLine(state)
	}
	return nil
}

func (cmd *Cmd) editMoveLeft(state *State) error {
	if state.Pos > 0 {
		state.Pos--
		cmd.refreshLine(state)
	}
	return nil
}

func (cmd *Cmd) editMoveRight(state *State) error {
	if state.Pos != len(state.Buf) {
		state.Pos++
		cmd.refreshLine(state)
	}
	return nil
}

func (cmd *Cmd) editInsert(state *State, ch byte) error {

	if len(state.Buf) == state.Pos {
		state.Buf += string(ch)
		state.Pos++

		if len(cmd.prompt)+len(state.Buf) < state.Cols && cmd.hintsHandler == nil {
			// Avoid a full update of the line in the trivial case.
			if state.MaskMode {
				cmd.out.WriteString("*")
			} else {
				cmd.out.WriteString(string(ch))
			}
			return nil
		} else {
			cmd.refreshLine(state)
		}

	} else {
		index := state.Pos
		state.Buf = state.Buf[:index] + string(ch) + state.Buf[index:]
		state.Pos++
		cmd.refreshLine(state)
	}

	return nil
}

func (cmd *Cmd) readChar() (byte, error) {
	ch := make([]byte, 1)
	if _, err := cmd.in.Read(ch); err != nil {
		return 0, err
	}

	return ch[0], nil
}

// This function is the core of the line editing capability.
// The resulting string is put into 'buf' when the user type enter, or when ctrl+d is typed.
func (cmd *Cmd) editLine(maskMode bool) (string, error) {

	// Populate the state that we pass to functions implementing specific editing functionalities.
	state := State{
		Cols:     cmd.getColumns(),
		MaskMode: maskMode,
	}

	// The latest history entry is always our current buffer, that initially is just an empty string.
	cmd.addHistoryEntry("")

	if _, err := cmd.out.WriteString(cmd.prompt); err != nil {
		return "", err
	}

	for {
		ch, err := cmd.readChar()
		if err != nil {
			return "", err
		}

		// Only autocomplete when the callback is set.
		if KeyAction(ch) == cmd.completeKey {
			if err := cmd.completeLine(&state); err != nil {
				return state.Buf, err
			}

			// maybe not right?
			continue
		}

		seq := make([]rune, 5)
		switch KeyAction(ch) {
		case LineFeed, Enter:
			cmd.history = cmd.history[:len(cmd.history)-1]

			if cmd.hintsHandler != nil {
				// Force a refresh without hints to leave the previous line as the user typed it after a newline.
				hc := cmd.hintsHandler
				cmd.hintsHandler = nil
				cmd.refreshLine(&state)
				cmd.hintsHandler = hc
			}

			return state.Buf, nil
		case CtrlC: // ctrl-c
			return "", ErrInterrupted
		case CtrlZ: // ctrl-z
			/*
				#ifdef SIGTSTP
					// send ourselves SIGSUSP
					disableRawMode(in_fd_);
					raise(SIGTSTP);
					// and resume
					enableRawMode(in_fd_);
					cmd.RefreshLine(&state);
				#endif
			*/
			continue
		case Backspace, CtrlH:
			cmd.editBackspace(&state)
		case CtrlD: // ctrl-d, remove char at right of cursor, or if the line is empty, act as end-of-file.
			if state.Buf != "" {
				cmd.editDelete(&state)
			} else {
				cmd.history = cmd.history[:len(cmd.history)-1]
				return "", ErrEOF
			}
		case CtrlT: // ctrl-t, swaps current character with previous.
			/*
				if (state.pos > 0 && state.pos < state.buf.size()) {
					std::swap(state.buf[state.pos], state.buf[state.pos - 1]);

					if (state.pos != state.buf.size() - 1) {
						state.pos++;
					}
					cmd.RefreshLine(&state);
				}
			*/
		case CtrlB: // ctrl-b
			cmd.editMoveLeft(&state)
		case CtrlF: // ctrl-f
			cmd.editMoveRight(&state)
		case CtrlP: // ctrl-p
			cmd.editHistoryNext(&state, Prev)
		case Escape: // escape sequence
			// Read the next two bytes representing the escape sequence.
			// Use two calls to handle slow terminals returning the two chars at different times.
			b, err := cmd.readChar()
			if err != nil {
				break
			}
			seq[0] = rune(b)

			b, err = cmd.readChar()
			if err != nil {
				break
			}
			seq[1] = rune(b)

			// ESC [ sequences.
			if seq[0] == '[' {
				if unicode.IsDigit(seq[1]) {
					b, err = cmd.readChar()
					if err != nil {
						break
					}
					seq[2] = rune(b)

					switch seq[2] {
					case '~':
						switch seq[1] {
						case '3': // Delete key.
							cmd.editDelete(&state)
						}
					case ';':
						// Read the next two bytes representing the escape sequence.
						// Use two calls to handle slow terminals returning the two chars at different times.
						b, err = cmd.readChar()
						if err != nil {
							break
						}
						seq[3] = rune(b)

						b, err = cmd.readChar()
						if err != nil {
							break
						}
						seq[4] = rune(b)

						if seq[3] == '5' && seq[4] == 'D' {
							cmd.editMovePrevWord(&state)
						} else if seq[3] == '5' && seq[4] == 'C' {
							cmd.editMoveNextWord(&state)
						}
					}

				} else {
					switch seq[1] {
					case 'A': // Up
						cmd.editHistoryNext(&state, Prev)
					case 'B': // Down
						cmd.editHistoryNext(&state, Next)
					case 'C': // Right
						cmd.editMoveRight(&state)
					case 'D': // Left
						cmd.editMoveLeft(&state)
					case 'H': // Home
						cmd.editMoveHome(&state)
					case 'F': // End
						cmd.editMoveEnd(&state)
					}
				}
			} else if seq[0] == 'O' {
				// ESC O sequences.
				switch seq[1] {
				case 'H': // Home
					cmd.editMoveHome(&state)
				case 'F': // End
					cmd.editMoveEnd(&state)
				}
			}
		case CtrlN: // ctrl-n
			cmd.editHistoryNext(&state, Next)
		case CtrlU: // Ctrl+u, delete the whole line.
			state.Buf = ""
			state.Pos = 0
			cmd.refreshLine(&state)
		case CtrlK: // Ctrl+k, delete from current to end of line.
			state.Buf = state.Buf[:state.Pos]
			cmd.refreshLine(&state)
		case CtrlA: // Ctrl+a, go to the start of the line
			cmd.editMoveHome(&state)
		case CtrlE: // ctrl+e, go to the end of the line
			cmd.editMoveEnd(&state)
		case CtrlL: // ctrl+l, clear screen
			cmd.ClearScreen()
			cmd.refreshLine(&state)
		case CtrlW: // ctrl+w, delete previous word
			//cmd.EditDeletePreviousWord(&state)
		default:
			if err := cmd.editInsert(&state, ch); err != nil {
				return "", err
			}
		}
	}
}

// This function calls the line editing function editLine() using the STDIN file descriptor set in raw mode.
func (cmd *Cmd) readLineRaw(maskMode bool) (string, error) {

	err := cmd.enableRawMode(cmd.in.Fd())
	if err != nil {
		return "", err
	}

	buf, err := cmd.editLine(maskMode)
	if err != nil {
		return "", err
	}

	cmd.disableRawMode(cmd.in.Fd())
	cmd.out.WriteString("\r\n")
	return buf, nil
}

func (cmd *Cmd) restore() {
	cmd.saveHistory()

	// At exit we'll try to fix the terminal to the initial conditions.
	cmd.disableRawMode(cmd.in.Fd())
}

// Move cursor on the right one word
func (cmd *Cmd) editMoveNextWord(state *State) {
	for state.Pos < len(state.Buf) && state.Buf[state.Pos] == ' ' {
		state.Pos++
	}

	for state.Pos < len(state.Buf) && state.Buf[state.Pos] != ' ' {
		state.Pos++
	}

	cmd.refreshLine(state)
}

// Move cursor on the left one word
func (cmd *Cmd) editMovePrevWord(state *State) {
	for state.Pos > 0 && state.Buf[state.Pos-1] == ' ' {
		state.Pos--
	}

	for state.Pos > 0 && state.Buf[state.Pos-1] != ' ' {
		state.Pos--
	}

	cmd.refreshLine(state)
}

// Move cursor to the start of the line.
func (cmd *Cmd) editMoveHome(state *State) {
	if state.Pos != 0 {
		state.Pos = 0
		cmd.refreshLine(state)
	}
}

// Move cursor to the end of the line.
func (cmd *Cmd) editMoveEnd(state *State) {
	if state.Pos != len(state.Buf) {
		state.Pos = len(state.Buf)
		cmd.refreshLine(state)
	}
}

// Delete the character at the right of the cursor without altering the cursor position.
// Basically this is what happens with the "Delete" keyboard key.
func (cmd *Cmd) editDelete(state *State) {
	if state.Buf != "" && state.Pos < len(state.Buf) {
		state.Buf = state.Buf[0:state.Pos] + state.Buf[state.Pos+1:]
		cmd.refreshLine(state)
	}
}

// Substitute the currently edited line with the next or previous history entry as specified by 'dir'.
func (cmd *Cmd) editHistoryNext(state *State, dir Direction) {
	if len(cmd.history) != 0 {

		// Update the current history entry before to overwrite it with the next one.
		cmd.history[len(cmd.history)-1-state.HistoryIndex] = state.Buf
		switch dir {
		case Prev:
			state.HistoryIndex++
			if state.HistoryIndex >= len(cmd.history) {
				state.HistoryIndex = len(cmd.history) - 1
				return
			}
		case Next:
			if state.HistoryIndex == 0 {
				return
			}
			state.HistoryIndex--
		}

		// Show the new entry
		state.Buf = cmd.history[len(cmd.history)-1-state.HistoryIndex]
		state.Pos = len(state.Buf)
		cmd.refreshLine(state)
	}
}

func (cmd *Cmd) nextLine(maskMode bool) (string, error) {

	if !isAtty(cmd.in.Fd()) || isUnsupportedTerm() {
		// Not a tty: read from file / pipe.
		return cmd.readLineNoTTY()
	} else if isUnsupportedTerm() {
		cmd.out.WriteString(cmd.prompt)
		return cmd.readLineNoTTY()
	} else {
		return cmd.readLineRaw(maskMode)
	}
}

func (cmd *Cmd) Run(ctx context.Context) error {

	cmd.loadHistory()

	if isAtty(cmd.in.Fd()) {
		if err := termios.Tcgetattr(cmd.in.Fd(), &cmd.oldTermios); err != nil {
			return err
		}
	}

	defer cmd.restore()

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
			line, err := cmd.nextLine(false)
			if err != nil {
				return err
			}

			if line == "" {
				continue
			}

			cmd.oneCmd(ctx, line)
		}
	}
}

// This is an helper function for editLine() and is called when the user types the <tab> key in order to complete the string currently in the input.
// The state of the editing is encapsulated into the pointed State structure as described in the structure definition.
func (cmd *Cmd) completeLine(state *State) error {

	completions := make([]string, 0, len(cmd.commands))
	for name := range cmd.commands {
		if strings.HasPrefix(name, state.Buf) {
			completions = append(completions, name)
		}
	}

	if len(completions) == 0 {
		cmd.Beep()
	} else {
		stop := false
		i := 0

		for !stop {
			// Show completion or original buffer
			if i < len(completions) {
				saved := *state
				state.Pos = len(completions[i])
				state.Buf = completions[i]
				cmd.refreshLine(state)
				state.Pos = saved.Pos
				state.Buf = saved.Buf

			} else {
				cmd.refreshLine(state)
			}

			ch, err := cmd.readChar()
			if err != nil {
				return err
			}

			switch KeyAction(ch) {
			case Tab: // tab
				i = (i + 1) % (len(completions) + 1)
				if i == len(completions) {
					cmd.Beep()
				}
			case Escape: // escape
				// Re-show original buffer
				if i < len(completions) {
					cmd.refreshLine(state)
				}
				stop = true
			default:
				// Update buffer and return
				if i < len(completions) {
					state.Buf = completions[i]
					state.Pos = len(state.Buf)
				}
				stop = true
			}
		}
	}

	return nil
}

func (cmd *Cmd) RegisterCommand(name string, handler CommandFunc) {
	cmd.commands[name] = handler
}

// Register a hits function to be called to show hits to the user at the right of the prompt.
func (cmd *Cmd) SetHintsCallback(fn HintFunc) {
	cmd.hintsHandler = fn
}
