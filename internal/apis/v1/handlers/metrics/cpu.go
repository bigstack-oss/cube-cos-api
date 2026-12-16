package metrics

import (
	"fmt"

	"github.com/bigstack-oss/cube-cos-api/internal/cubecos"
)

func (h *helper) getCpuUsage() (any, error) {
	switch h.viewType {
	case "summary":
		return h.getCpuUsageSummary()
	case "history":
		return h.getCpuUsageHistory()
	case "rank":
		return h.getCpuUsageRank()
	default:
		return nil, fmt.Errorf(
			"invalid view type(%s) to get cpu metrics",
			h.viewType,
		)
	}
}

func (h *helper) getCpuUsageSummary() (any, error) {
	switch h.entityType {
	case "host":
		return cubecos.GetHostCpuSummary(h.entityId)
	case "hosts":
		return cubecos.GetHostsCpuSummary()
	default:
		return nil, fmt.Errorf(
			"invalid entity type(%s) to get cpu summary",
			h.entityType,
		)
	}
}

func (h *helper) getCpuUsageHistory() (any, error) {
	switch h.entityType {
	case "host":
		r, err := h.genPastRange()
		if err != nil {
			return nil, err
		}

		return cubecos.GetHostCpuHistory(h.entityId, r)
	default:
		return nil, fmt.Errorf(
			"invalid entity type(%s) to get cpu history",
			h.entityType,
		)
	}
}

func (h *helper) getCpuUsageRank() (any, error) {
	switch h.entityType {
	case "hosts":
		return cubecos.GetHostsCpuUsageRank(h.head)
	case "vms":
		return cubecos.GetVmsCpuUsageRank(h.head)
	default:
		return nil, fmt.Errorf(
			"invalid entity type(%s) to get cpu rank",
			h.entityType,
		)
	}
}
