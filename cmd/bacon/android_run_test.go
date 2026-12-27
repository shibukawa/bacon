package main

import "testing"

func TestAndroidNames(t *testing.T) {
	for ref, want := range map[string][2]bool{
		"android:34":                   {true, true},
		"android:34-hybrid-x86_64":     {true, true},
		"docker.io/library/android:34": {true, true},
		"android":                      {false, true},
		"android:latest":               {false, true},
		"android:35":                   {false, true},
		"android:37":                   {true, true},
		"android:37-hybrid-x86_64":     {true, true},
		"android:34-hybrid-mips":       {false, true},
		"android:34-foo":               {false, true},
		"ghcr.io/x/android:34":         {false, false},
		"alpine":                       {false, false},
	} {
		if got := [2]bool{isPulledAndroid(ref), isAndroidName(ref)}; got != want {
			t.Errorf("%s: pulled, android %v, want %v", ref, got, want)
		}
	}
}
