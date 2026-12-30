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
		"android:17":                   {true, true},
		"android:14-x86_64":            {true, true},
		"android:17-arm64":             {true, true},
		"android:16":                   {true, true},
		"android:36":                   {true, true},
		"android:17-play":              {true, true},
		"android:17-play-arm64":        {true, true},
		"android:14-play":              {false, true},
		"android:17-player":            {false, true},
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

func TestCanonicalAndroid(t *testing.T) {
	for in, want := range map[string]string{
		"android:34":                   "android:14",
		"android:34-hybrid-x86_64":     "android:14-x86_64",
		"android:17":                   "android:17",
		"android:37-x86_64":            "android:17-x86_64",
		"android:37-play":              "android:17-play",
		"android:17-play-x86_64":       "android:17-play-x86_64",
		"android:36":                   "android:16",
		"docker.io/library/android:14": "android:14",
		"alpine":                       "alpine",
	} {
		if got := canonicalAndroid(in); got != want {
			t.Errorf("canonicalAndroid(%q) = %q, want %q", in, got, want)
		}
	}
}
