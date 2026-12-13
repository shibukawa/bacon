package vm

// FilesMapped returns how many chunks were mapped from files so far.
func FilesMapped() int64 { return filesMapped.Load() }
