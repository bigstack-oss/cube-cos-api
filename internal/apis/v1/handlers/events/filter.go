package events

import (
	"fmt"
	"strings"

	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/cubecos"
	"go.mongodb.org/mongo-driver/bson"
)

func (h *helper) noFilterSpecified() bool {
	return !h.isTypesRequired() &&
		!h.isSeveritiesRequired() &&
		!h.isCategoriesRequired() &&
		!h.isEventIdsRequired()
}

func (h *helper) genListingFilter() (bson.M, error) {
	filter, err := h.genTimeFilter()
	if err != nil {
		return nil, err
	}

	if h.isIdRequired() {
		filter["key"] = h.eventId
	}

	matchAny(filter, "category", h.categories)
	matchAny(filter, "severity", h.severities)
	matchAny(filter, "host", h.hosts)
	matchAny(filter, "instance", h.instances)
	return filter, nil
}

// genRankFilter also returns the columns that the type's events are counted by.
func (h *helper) genRankFilter() (bson.M, []string, error) {
	filter, err := h.genTimeFilter()
	if err != nil {
		return nil, nil, err
	}

	matchAny(filter, "category", h.categories, h.category)
	switch h.eventType {
	case "system":
		matchAny(filter, "severity", h.severities, h.severity)
		return filter, []string{"key", "category", "severity"}, nil
	case "host":
		matchAny(filter, "host", h.hosts, h.host)
		return filter, []string{"key", "category", "host"}, nil
	case "instance":
		matchAny(filter, "instance", h.instances, h.instance)
		return filter, []string{"key", "category", "instance", "vm_name"}, nil
	}

	return nil, nil, fmt.Errorf("unsupported event type: %s", h.eventType)
}

func (h *helper) genTimeFilter() (bson.M, error) {
	start, stop, err := queries.GetTimeRange(h.c)
	if err != nil {
		return nil, err
	}

	return cubecos.EventsBetween(start, stop), nil
}

// matchAny narrows the filter to the values given for a column, or to the single one when the
// list is empty. Without either, the column stays open.
func matchAny(filter bson.M, column string, values []string, single ...string) {
	if len(values) == 0 {
		for _, value := range single {
			if value != "" {
				values = append(values, value)
			}
		}
	}

	if len(values) > 0 {
		filter[column] = bson.M{"$in": values}
	}
}

func (h *helper) filteredPredefinedEvents(list []predefinedEvent) []predefinedEvent {
	if h.isTypesRequired() {
		list = h.filterByTypes(list)
	}

	if h.isCategoriesRequired() {
		list = h.filterByCategories(list)
	}

	if h.isSeveritiesRequired() {
		list = h.filterBySeverities(list)
	}

	if h.isEventIdsRequired() {
		list = h.filterByEventIds(list)
	}

	return list
}

func (h *helper) filterByTypes(list []predefinedEvent) []predefinedEvent {
	filtered := []predefinedEvent{}
	for _, event := range list {
		for _, eventType := range h.eventTypes {
			if strings.EqualFold(event.Type, eventType) {
				filtered = append(filtered, event)
				break
			}
		}
	}

	return filtered
}

func (h *helper) filterByCategories(list []predefinedEvent) []predefinedEvent {
	filtered := []predefinedEvent{}
	for _, event := range list {
		for _, category := range h.categories {
			if strings.EqualFold(event.Category, category) {
				filtered = append(filtered, event)
				break
			}
		}
	}

	return filtered
}

func (h *helper) filterBySeverities(list []predefinedEvent) []predefinedEvent {
	filtered := []predefinedEvent{}
	for _, event := range list {
		for _, severity := range h.severities {
			if strings.EqualFold(event.Severity, severity) {
				filtered = append(filtered, event)
				break
			}
		}
	}

	return filtered
}

func (h *helper) filterByEventIds(list []predefinedEvent) []predefinedEvent {
	filtered := []predefinedEvent{}
	for _, event := range list {
		for _, eventId := range h.eventIds {
			if strings.EqualFold(event.Id, eventId) {
				filtered = append(filtered, event)
				break
			}
		}
	}

	return filtered
}
