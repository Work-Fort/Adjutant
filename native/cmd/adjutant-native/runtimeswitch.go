// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log"
	"os"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
)

// handOff asks the image's supervisor (runtimeswitch) to start the other
// runtime of the combined image when runtime names it. It returns true when
// the request is written; the caller then returns runtimeswitch.ExitCode from
// run, so every deferred cleanup (the sharkfin watch child, the drain server,
// webhooks, isolation teardown) runs before the other runner starts. It
// returns false, and the runner goes on as before, when no supervisor runs,
// runtime is this runner's own, or the request cannot be written.
func handOff(runtime string) bool {
	next := runtimeswitch.Target(os.Getenv, config.RuntimeName, runtime)
	if next == "" {
		return false
	}
	if err := runtimeswitch.Request(os.Getenv, next); err != nil {
		log.Printf("adjutant-native: the profile or environment names runtime %s, but the hand-over failed: %v", next, err)
		return false
	}
	log.Printf("adjutant-native: the profile or environment names runtime %s; handing over to it", next)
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
