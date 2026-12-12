// Command cat copies its input to its output after printing its arguments.
package main

import (
	"fmt"
	"io"
	"os"
)

func main() {
	fmt.Println(os.Args[1:])
	io.Copy(os.Stdout, os.Stdin)
	os.Exit(len(os.Args))
}
