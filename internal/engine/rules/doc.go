// Package rules holds the rules of a run that the engine applies and that
// others must apply just as it does: what a task's dependencies allow, how
// long a rate-limited attempt waits, how many agent runs an attempt takes,
// the environment and the checks of a task, and the document an attempt is
// judged by. cassette predicts a run with them and verify checks one, without
// importing the engine. It keeps no
// state and reaches the outside only through the Executor it is given.
package rules
