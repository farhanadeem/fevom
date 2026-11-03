package main

import (
	"slices"
	"testing"
)

func TestInitsCgroupIsLeftOutWhileTheAgentIsBusy(t *testing.T) {
	if got := memoryTree(true).Others; slices.Contains(got, initCgroup) || !slices.Contains(got, viewCgroup) {
		t.Errorf("busy: %v", got)
	}
	if got := memoryTree(false).Others; !slices.Contains(got, initCgroup) || !slices.Contains(got, viewCgroup) {
		t.Errorf("not busy: %v", got)
	}
	if !slices.Contains(engineTree.Others, initCgroup) {
		t.Errorf("the tree init keeps lost init's cgroup: %v", engineTree.Others)
	}
}
