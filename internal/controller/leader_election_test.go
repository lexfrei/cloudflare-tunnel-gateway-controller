package controller

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestApplyLeaderElection(t *testing.T) {
	t.Parallel()

	t.Run("on: the stock lease handling, without a release on stop", func(t *testing.T) {
		t.Parallel()

		var options ctrl.Options
		applyLeaderElection(&options, &Config{LeaderElect: true, LeaderElectName: "rel-leader", LeaderElectNS: "ns"}, logr.Discard())

		assert.Equal(t, ctrl.Options{
			LeaderElection:          true,
			LeaderElectionID:        "rel-leader",
			LeaderElectionNamespace: "ns",
		}, options)
	})

	t.Run("off: leaves every leader election option unset", func(t *testing.T) {
		t.Parallel()

		var options ctrl.Options
		applyLeaderElection(&options, &Config{LeaderElectName: "rel-leader", LeaderElectNS: "ns"}, logr.Discard())

		assert.Equal(t, ctrl.Options{}, options)
	})
}
