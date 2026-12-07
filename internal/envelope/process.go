package envelope

import "os"

// Process returns the process's stdin, stdout, and stderr. It is the only
// place in device-slot that names them.
func Process() Streams {
	return Streams{
		In:     os.Stdin,
		Out:    os.Stdout,
		Err:    os.Stderr,
		OutTTY: isTerminal(os.Stdout.Fd()),
		InTTY:  isTerminal(os.Stdin.Fd()),
		ErrTTY: isTerminal(os.Stderr.Fd()),
	}
}
