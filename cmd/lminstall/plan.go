package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/lmctl-ai/lminstall/internal/driver"
)

func planCLI(args []string) int {
	var programsFile, systemSpec, asked string
	asJSON := false
	var names []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			asJSON = true
		case "--programs", "--system", "--version":
			flag := args[i]
			i++
			if i == len(args) {
				fmt.Fprintln(os.Stderr, flag+" needs a value")
				return 2
			}
			switch flag {
			case "--programs":
				programsFile = args[i]
			case "--system":
				systemSpec = args[i]
			case "--version":
				asked = args[i]
			}
		default:
			if strings.HasPrefix(args[i], "-") {
				fmt.Fprintln(os.Stderr, "unknown flag", args[i])
				return 2
			}
			names = append(names, args[i])
		}
	}
	osName, cpu, libc, err := driver.ParseSystem(systemSpec)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	var bytecode []byte
	if programsFile != "" {
		bytecode, err = os.ReadFile(programsFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	plans, err := driver.Plan(ctx, driver.Options{
		Bytecode: bytecode,
		OS:       osName,
		CPU:      cpu,
		Libc:     libc,
		Asked:    asked,
		Filter:   names,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(plans); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	} else {
		for _, p := range plans {
			fmt.Printf("%s\t%s\t%s\t%s-%s\n", p.Program, p.Status, p.Version, p.OS, p.CPU)
			if p.Reason != "" {
				fmt.Printf("  reason: %s\n", p.Reason)
			}
			for _, s := range p.Steps {
				fmt.Printf("  %s\t%s\n", s.Op, strings.Join(s.Args, " | "))
			}
		}
	}
	code := 0
	for _, p := range plans {
		if p.Status == "unavailable" && code == 0 {
			code = 3
		} else if p.Status != "ok" && p.Status != "unavailable" {
			code = 1
		}
	}
	return code
}
