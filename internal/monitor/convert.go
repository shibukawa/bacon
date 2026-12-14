package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/shibukawa/bdf/converter"
	_ "github.com/shibukawa/bdf/converter/csv"
	_ "github.com/shibukawa/bdf/converter/docx"
	_ "github.com/shibukawa/bdf/converter/parquet"
	_ "github.com/shibukawa/bdf/converter/pdf"
	_ "github.com/shibukawa/bdf/converter/pptx"
	_ "github.com/shibukawa/bdf/converter/xlsx"
)

// The files come from anywhere, so they are read in a process of its own. It
// may fail or use up its limits without harm to the server.
const (
	convertTime   = time.Minute
	convertMemory = 2 << 30
)

// converted has the formats of bdf for the kinds of httptap that it shows.
var converted = map[string]string{"pdf": "pdf", "word": "docx", "excel": "xlsx", "powerpoint": "pptx", "csv": "csv", "parquet": "parquet"}

// convert returns the path of a file as BDF, which the page can draw.
func (s *Server) convert(ctx context.Context, path, kind, name string) (string, error) {
	format := converted[kind]
	if format == "" {
		return "", errors.New("files of this kind are not converted")
	}
	out := path + ".bdf"
	select { // one after the other: two pages may ask for the same
	case s.converting <- struct{}{}:
		defer func() { <-s.converting }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, convertTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "convert", format, path, name)
	cmd.Env = append(os.Environ(), s.convertEnv...)
	var msg bytes.Buffer
	cmd.Stderr = &msg
	err = cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("the conversion took longer than %v", convertTime)
	}
	if err != nil {
		os.Remove(path + ".new")
		text, _, _ := strings.Cut(strings.TrimSpace(msg.String()), "\n")
		if text == "" {
			text = err.Error()
		}
		return "", errors.New("cannot show this file: " + text)
	}
	return out, nil
}

// Convert is the process that converts a file: the arguments are the format,
// the path and the name that the file had. It returns the exit code.
func Convert(args []string) int {
	if len(args) != 3 {
		fmt.Fprintln(os.Stderr, "bacon: this command is used internally by bacon serve")
		return 2
	}
	go func() {
		var m runtime.MemStats
		for range time.Tick(200 * time.Millisecond) {
			if runtime.ReadMemStats(&m); m.HeapInuse > convertMemory {
				fmt.Fprintln(os.Stderr, "it needs too much memory")
				os.Exit(1)
			}
		}
	}()
	if err := toBDF(args[0], args[1], args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func toBDF(format, path, name string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	res, err := converter.Convert(in, st.Size(), format, &converter.Options{FileName: filepath.Base(name)})
	if errors.Is(err, converter.ErrPasswordRequired) {
		return errors.New("it needs a password")
	}
	if err != nil {
		return err
	}
	out, err := os.Create(path + ".new")
	if err != nil {
		return err
	}
	err = res.Doc.WriteSingle(out)
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(path+".new", path+".bdf")
}
