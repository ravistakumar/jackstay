// Package crashdemo holds the test of the crash demo, run.sh, which kills
// the jackstay daemon with SIGKILL while a command stage runs and shows the
// run finish with the stage run once, then shows `jackstay verify` catch a
// byte flipped in the run's journal. See README.md beside it. The package
// has no code of its own outside its test.
package crashdemo
