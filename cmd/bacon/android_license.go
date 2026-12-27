package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/shibukawa/bacon/internal/androidimg"
	"golang.org/x/term"
)

// errLicense: the user did not agree to the SDK's license.
var errLicense = errors.New("the SDK's license was not accepted")

// acceptLicense makes sure that the user agreed to the license of the SDK's
// system image d, as sdkmanager does: the license that the SDK's repository
// names for it, shown in a terminal and agreed to with y. An agreement is
// kept by the license's ID and the SHA-256 of its text in dir/licenses, so
// that a changed text is asked for again. accept agrees without asking
// (--accept-license). The mark of earlier versions, which agreed to the
// SDK's terms without a text, counts for the image of then.
func acceptLicense(ctx context.Context, dir string, d androidimg.Download, accept bool) error {
	l, err := androidimg.LicenseOf(ctx, d)
	if err != nil {
		if _, serr := os.Stat(filepath.Join(dir, "sdk-license-accepted")); serr == nil {
			return nil // agreed before; the text cannot be read now
		}
		if accept {
			return nil
		}
		return fmt.Errorf("cannot read the license of %s to ask about it: %w", d.File(), err)
	}
	mark := filepath.Join(dir, "licenses", l.ID)
	if b, err := os.ReadFile(mark); err == nil && strings.TrimSpace(string(b)) == l.Sum() {
		return nil
	}
	if !accept {
		if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
			return fmt.Errorf("%w: %s comes with the license %s, which needs agreeing to: run in a terminal to read it, or with --accept-license", errLicense, d.File(), l.ID)
		}
		fmt.Printf("\nThe Android SDK's system image (%s) comes with this license (%s):\n\n%s\n\n", d.File(), l.ID, l.Text)
		ok, err := askYes("Do you accept the license '" + l.ID + "'? [y/N]: ")
		if err != nil {
			return err
		}
		if !ok {
			return errLicense
		}
	}
	if err := os.MkdirAll(filepath.Dir(mark), 0o755); err != nil {
		return err
	}
	return os.WriteFile(mark, []byte(l.Sum()+"\n"), 0o644)
}

// askYes asks a question that y or yes answers.
func askYes(question string) (bool, error) {
	fmt.Print(question)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		fmt.Println()
		return false, nil
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes", nil
}
