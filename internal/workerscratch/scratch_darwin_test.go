package workerscratch

import "testing"

func adoptTestOrphans(*testing.T) func(int) { return func(int) {} }
