// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"strings"
	"testing"
)

func TestIntFromEnv(t *testing.T) {
	t.Setenv("CHAOS_TEST_INT", "")
	if got := IntFromEnv("CHAOS_TEST_INT", 7); got != 7 {
		t.Fatalf("unset must be the default, got %d", got)
	}
	for _, bad := range []string{"x", "0", "-3", "1.5"} {
		t.Setenv("CHAOS_TEST_INT", bad)
		if got := IntFromEnv("CHAOS_TEST_INT", 7); got != 7 {
			t.Fatalf("%q is not a positive integer: the default must apply, got %d", bad, got)
		}
	}
	t.Setenv("CHAOS_TEST_INT", "512")
	if got := IntFromEnv("CHAOS_TEST_INT", 7); got != 512 {
		t.Fatalf("got %d, want 512", got)
	}
}

func TestBigdataSizing(t *testing.T) {
	// 256 MiB on each of three primaries, in values of 1 KiB.
	if got := BigdataBallastKeys(256, 1024); got != 786432 {
		t.Fatalf("BigdataBallastKeys = %d, want 786432", got)
	}
	if f := BigdataTimeoutFactor(128); f != 1 {
		t.Errorf("below the base size the timeouts are the regular ones, got %v", f)
	}
	if f := BigdataTimeoutFactor(1024); f != 4 {
		t.Errorf("four times the base size, four times the timeouts, got %v", f)
	}
	// The data and its overhead fit under maxmemory with room for the load.
	if got := BigdataMaxmemoryMiB(256); got != 421 {
		t.Errorf("BigdataMaxmemoryMiB(256) = %d, want 421", got)
	}
}

func TestBigdataClusterOptions(t *testing.T) {
	opts := BigdataClusterOptions("redis-cluster", "ns", 3, 1, 256)
	if !strings.Contains(opts.Config, "maxmemory 421mb") || strings.Contains(opts.Config, "maxmemory 200mb") {
		t.Fatalf("the maxmemory of the nodes must follow the data:\n%s", opts.Config)
	}
	if !strings.Contains(opts.Config, "maxmemory-policy volatile-lru") {
		t.Fatalf("the rest of the configuration must be kept:\n%s", opts.Config)
	}
	if limit := opts.RedisResources.Limits.Memory().String(); limit != "842Mi" {
		t.Errorf("the memory limit leaves the same again for the fork, got %s", limit)
	}
	// The regular options are not touched.
	regular := ReplicatedClusterOptions("redis-cluster", "ns", 3, 1, false)
	if limit := regular.RedisResources.Limits.Memory().String(); limit != "512Mi" {
		t.Errorf("the regular options changed: %s", limit)
	}
}
