package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"layerstitch/internal/fixture"
	"layerstitch/oci"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: layerstitch-fixture generate|serve [flags]")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	out := flags.String("out", "", "path for layout")
	ready := flags.String("ready-file", "", "write loopback address here after binding")
	zstd := flags.Bool("zstd", false, "add a mixed tar/gzip/zstd leaf under the zstd tag")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	data, err := fixture.Standard()
	if err != nil {
		return err
	}
	if *zstd {
		if err := fixture.AddZstdLeaf(data); err != nil {
			return err
		}
	}
	switch args[0] {
	case "generate":
		if *out == "" {
			return fmt.Errorf("-out required")
		}
		if _, err := os.Stat(filepath.Join(*out, "oci-layout")); err == nil {
			layout, err := oci.OpenLayout(*out)
			if err != nil {
				return err
			}
			_ = layout
			return nil
		}
		return data.Write(*out)
	case "serve":
		if *ready == "" {
			return fmt.Errorf("-ready-file required")
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		defer listener.Close()
		if err := os.WriteFile(*ready, []byte("http://"+listener.Addr().String()+"\n"), 0644); err != nil {
			return err
		}
		return http.Serve(listener, data.Registry())
	default:
		return fmt.Errorf("unknown fixture operation")
	}
}
