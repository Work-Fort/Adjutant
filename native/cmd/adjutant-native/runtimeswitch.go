// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log"
	"os"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
)

// exitProcess is os.Exit, replaced in tests.
var exitProcess = os.Exit

// handOff hands the agent to the other runtime of the combined image when
// runtime names it and the image's supervisor runs (runtimeswitch). It
// returns false, and the runner goes on as before, otherwise or when the
// request cannot be written. Each cleanup runs after the request is written
// and before the runner exits, for example to stop a child process.
func handOff(runtime string, cleanup ...func()) bool {
	next := runtimeswitch.Target(os.Getenv, config.RuntimeName, runtime)
	if next == "" {
		return false
	}
	if err := runtimeswitch.Request(os.Getenv, next); err != nil {
		log.Printf("adjutant-native: the Hive profile names runtime %s, but the hand-over failed: %v", next, err)
		return false
	}
	log.Printf("adjutant-native: the Hive profile names runtime %s; handing over to it (exit %d)", next, runtimeswitch.ExitCode)
	for _, f := range cleanup {
		f()
	}
	exitProcess(runtimeswitch.ExitCode)
	return true
}

// provisionedRuntime is the runtime Hive's provisioning asks for: the
// profile's, else the agent record's.
func provisionedRuntime(prov hive.ProvisioningResponse) string {
	if prov.Profile != nil && prov.Profile.Runtime != "" {
		return prov.Profile.Runtime
	}
	return prov.Agent.Runtime
}
