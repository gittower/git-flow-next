package mergestate_test

import (
	"os"
	"testing"

	"github.com/gittower/git-flow-next/test/testutil"
)

func TestMain(m *testing.M) {
	testutil.IsolateGitConfig()
	os.Exit(m.Run())
}
