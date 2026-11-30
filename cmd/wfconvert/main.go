// Command wfconvert converts a GitHub Actions workflow (YAML) into the native
// go-vcs workflow format (HCL).
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/go-vcs/actions/convert"
	"github.com/spf13/cobra"
)

// maxInput bounds what is read, before the parser's own bounds apply.
const maxInput = 8 << 20

var osExit = os.Exit

func main() {
	if err := RootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "wfconvert:", err)
		osExit(1)
	}
}

// RootCmd builds the command.
func RootCmd() *cobra.Command {
	var output string
	var force bool
	cmd := &cobra.Command{
		Use:   "wfconvert [flags] [workflow.yml]",
		Short: "Convert a GitHub Actions YAML workflow to go-vcs HCL",
		Long: `Convert a GitHub Actions workflow (YAML) to the native go-vcs workflow
format (HCL). The input is a file, or standard input when none is given or
the name is "-". The HCL goes to standard output unless -o names a file.

The result is checked before it is written: it is parsed again and its model
is compared with the model of the YAML. A workflow that cannot be written
exactly is refused, never approximated.

Comments, key order across blocks and layout of the YAML are not carried over.`,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := readInput(cmd.InOrStdin(), args)
			if err != nil {
				return err
			}
			out, err := convert.Convert(src)
			if err != nil {
				return err
			}
			if output == "" || output == "-" {
				_, err = cmd.OutOrStdout().Write(out)
				return err
			}
			flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
			if force {
				flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
			}
			f, err := os.OpenFile(output, flags, 0o644)
			if err != nil {
				if errors.Is(err, os.ErrExist) {
					return fmt.Errorf("%s exists; use --force to overwrite it", output)
				}
				return err
			}
			if _, err = f.Write(out); err != nil {
				f.Close()
				return err
			}
			return f.Close()
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "write the HCL to this file instead of standard output")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "overwrite the output file if it exists")
	return cmd
}

func readInput(stdin io.Reader, args []string) ([]byte, error) {
	r := stdin
	if len(args) == 1 && args[0] != "-" {
		f, err := os.Open(args[0])
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, maxInput+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxInput {
		return nil, fmt.Errorf("the input is longer than %d bytes", maxInput)
	}
	return b, nil
}
