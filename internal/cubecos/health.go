package cubecos

import (
	"fmt"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	ostime "time"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/aws"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/base"
	cuberr "github.com/bigstack-oss/cube-cos-api/internal/definition/v1/errors"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/events"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/health"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/services"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/status"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/time"
	json "github.com/json-iterator/go"
	"github.com/mohae/deepcopy"
	log "go-micro.dev/v5/logger"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	repairingCode         = 0
	defaultAggreateWindow = 10 * ostime.Minute
)

var (
	healthSummary = atomic.Pointer[Health]{}
	healthCheck   = "health: check module %s"
)

type Health struct {
	*base.DataCenter `json:"dataCenter,omitempty" bson:"dataCenter,omitempty"`
	*Overall         `json:"overall,omitempty" bson:"overall"`
	Services         []services.Service `json:"services" bson:"services"`
}

type Overall struct {
	Status status.Health `json:"status" bson:"status"`
}

type ModuleHealth struct {
	Category     string         `json:"category"`
	Name         string         `json:"name"`
	Module       string         `json:"module"`
	IsRepairable bool           `json:"isRepairable"`
	History      []health.Check `json:"history"`
	Status       status.Health  `json:"status"`
}

func (h *Health) HasUnhealthyService() bool {
	for _, svc := range h.Services {
		if svc.Status.Current != status.Ok {
			return true
		}
	}

	return false
}

func (h *Health) CopyEmptyServiceStruct() Health {
	return Health{
		DataCenter: h.DataCenter,
		Overall:    h.Overall,
	}
}

func (h *Health) SetRepairingStatus(service services.Service) {
	h.Status.Current = status.Repairing
	h.Status.IsFixing = true
	h.Status.Description = service.Status.Description
}

func IsRepairing() bool {
	_, err := exec.Command("hex_sdk", "is_repairing").Output()
	return isRepairingCode(err)
}

func IsRepairable() bool {
	if !IsDataCenterReady() {
		log.Errorf("healths: data center is not ready for repairing")
		return false
	}

	if base.CurrentRole == "" {
		log.Errorf("healths: role is not set for repairing")
		return false
	}

	return true
}

func GetUnhealthyServices() ([]services.Service, error) {
	unhealthy := map[string]services.Service{}

	for _, service := range OrderSensitiveServices {
		for _, module := range service.Modules {
			log.Infof(healthCheck, module.Name)
			if !module.IsRepairable {
				continue
			}

			if IsModuleHealthy(module.Name) {
				continue
			}

			setUnhealthyModule(unhealthy, service, module)
		}
	}

	return convertToList(unhealthy), nil
}

func setUnhealthyModule(unhealthy map[string]services.Service, service services.Service, module services.Module) {
	_, found := unhealthy[service.Name]
	if !found {
		unhealthy[service.Name] = service.CopyModuleEmptyStruct()
	}

	svc := unhealthy[service.Name]
	svc.Modules = append(svc.Modules, module)
	unhealthy[service.Name] = svc
}

func convertToList(unhealthyMap map[string]services.Service) []services.Service {
	unhealthySvcs := []services.Service{}
	for _, svc := range unhealthyMap {
		unhealthySvcs = append(unhealthySvcs, svc)
	}

	return unhealthySvcs
}

func IsModuleHealthy(moduleName string) bool {
	checkModule := fmt.Sprintf("health_%s_check", moduleName)
	out, err := exec.Command("hex_sdk", checkModule).CombinedOutput()
	if err == nil {
		return true
	}

	if IsExpectedEmptyStdOut(err) {
		return true
	}

	log.Errorf("healths: found unhealthy module %s(%s)", moduleName, string(out))
	return false
}

func RepairServiceHealth(service services.Service) error {
	errs := []error{}

	for _, module := range service.Modules {
		err := RepairModule(module.Name)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return cuberr.CombineErrors(errs)
}

func CheckServiceHealth(service services.Service) error {
	errs := []error{}
	for _, module := range service.Modules {
		if !IsModuleHealthy(module.Name) {
			errs = append(errs, fmt.Errorf("%s is still unhealthy", module.Name))
		}
	}

	return cuberr.CombineErrors(errs)
}

func RepairModule(moduleName string) error {
	repairModule := fmt.Sprintf("health_%s_repair", moduleName)
	out, err := exec.Command("hex_sdk", repairModule).CombinedOutput()
	if err == nil {
		return nil
	}

	if IsExpectedEmptyStdOut(err) {
		return nil
	}

	return fmt.Errorf(
		"healths: failed to repair module %s: %s",
		moduleName,
		string(out),
	)
}

func SyncHealthHistory() {
	services := GetServicesToCheckHealth()
	syncServiceHealth(&services)
	summary := genHealthSummary(services)
	healthSummary.Swap(&summary)
}

func GetHealthSummary() Health {
	summary := healthSummary.Load()
	if summary == nil {
		return Health{}
	}

	return *summary
}

func GetServiceHealthHistory(serviceName string, start, stop ostime.Time) []ModuleHealth {
	modules := ServiceToModules[serviceName]
	statuses := []ModuleHealth{}

	for _, module := range modules {
		history, err := GetModuleHealthHistory(module.Name, start, stop, true)
		if err != nil {
			continue
		}

		statuses = append(statuses, ModuleHealth{
			Category:     ServiceToCategory[serviceName],
			Name:         serviceName,
			Module:       module.Name,
			IsRepairable: IsRepairableModule(module.Name),
			History:      history,
		})
	}

	return statuses
}

// GetModuleHealthHistory returns the checks of a module from start up to stop, oldest first. With
// needsAggregate, they are reduced to one per window.
func GetModuleHealthHistory(module string, start, stop ostime.Time, needsAggregate bool) ([]health.Check, error) {
	filter := EventsBetween(start, stop)
	filter["component"] = module
	docs, err := findEvents(eventCollection("health"), filter, options.Find().SetSort(bson.M{"time": 1}))
	if err != nil {
		log.Errorf("healths: failed to get the history of module %s(%v)", module, err)
		return nil, err
	}

	checks := genHealthChecks(docs)
	if needsAggregate {
		checks = aggregateHealthsByTime(checks, defaultAggreateWindow)
	}

	setUnhealthLogUrl(&checks)
	return checks, nil
}

// getLastModuleCheck returns the newest check of the last 24 hours, or nil when there is none or
// the check is still running.
func getLastModuleCheck(module string) (*health.Check, error) {
	now := ostime.Now()
	filter := EventsBetween(now.Add(-time.Day), now)
	filter["component"] = module
	docs, err := findEvents(
		eventCollection("health"),
		filter,
		options.Find().SetSort(bson.M{"time": -1}).SetLimit(1),
	)
	if err != nil {
		log.Errorf("healths: failed to get the last check of module %s(%v)", module, err)
		return nil, err
	}

	checks := genHealthChecks(docs)
	if len(checks) == 0 {
		return nil, nil
	}

	return &checks[0], nil
}

func GetServicesToCheckHealth() []services.Service {
	services := deepcopy.Copy(OrderSensitiveServices).([]services.Service)
	for i := range services {
		if services[i].IsInternalViewOnly {
			services = slices.Delete(services, i, i+1)
			continue
		}

		services[i].Status = status.NewHealthOk()
	}

	return services
}

func GetRepairingInfo() (*services.ReairingInfo, error) {
	b, err := exec.Command("hex_sdk", "-v", "is_repairing").Output()
	if err != nil {
		return nil, err
	}

	info := services.ReairingInfo{}
	err = json.Unmarshal(b, &info)
	if err != nil {
		log.Errorf("healths: failed to unmarshal repairing info %s(%v)", string(b), err)
		return nil, err
	}

	return &info, nil
}

func setUnhealthLogUrl(history *[]health.Check) {
	for i, check := range *history {
		if !check.IsNg() {
			continue
		}

		if check.Error == nil {
			continue
		}

		if check.Error.Log == "" {
			continue
		}

		setPresignedUrl(&(*history)[i])
	}
}

func setPresignedUrl(check *health.Check) {
	h := aws.GetGlobalHelper()
	url, err := h.GenPresignedUrl("log", genHealthLogKey(check.Error.Log), time.Day*7)
	if err != nil {
		log.Errorf("healths: failed to generate presigned url(%v)", err)
		return
	}

	check.Error.Log = url
}

func genHealthLogKey(log string) string {
	return strings.TrimPrefix(log, "s3://log/")
}

func aggregateHealthsByTime(checks []health.Check, duration ostime.Duration) []health.Check {
	if len(checks) == 0 {
		return []health.Check{}
	}

	grouped := groupHealthsByTime(checks, duration)
	keys := getSortedTimeKeys(grouped)
	aggregated := []health.Check{}
	for i, key := range keys {
		if i == 0 {
			firstCheck := backfillFirstCheck(key)
			aggregated = append(aggregated, firstCheck)
		}

		picked := pickFixingOrOkOrNg(grouped[key])
		aggregated = append(aggregated, picked)
	}

	return aggregated
}

func backfillFirstCheck(t ostime.Time) health.Check {
	date, err := ostime.Parse(events.TimeLayout, t.Add(-defaultAggreateWindow).Local().String())
	if err != nil {
		return health.Check{}
	}

	return health.Check{
		Time:   time.RFC3339Z(date),
		Status: status.Ok,
	}
}

func groupHealthsByTime(checks []health.Check, duration ostime.Duration) map[ostime.Time][]health.Check {
	grouped := make(map[ostime.Time][]health.Check)

	for _, check := range checks {
		t, err := ostime.Parse(time.FormatRFC3339, check.Time)
		if err != nil {
			continue
		}

		key := t.Truncate(duration)
		grouped[key] = append(grouped[key], check)
	}

	return grouped
}

func getSortedTimeKeys(grouped map[ostime.Time][]health.Check) []ostime.Time {
	keys := make([]ostime.Time, 0, len(grouped))
	for key := range grouped {
		keys = append(keys, key)
	}

	sort.Slice(keys, func(i, j int) bool {
		return keys[i].Before(keys[j])
	})

	return keys
}

func pickFixingOrOkOrNg(group []health.Check) health.Check {
	for _, check := range group {
		if check.IsFix() {
			check.Status = status.Fixing
			return check
		}

		if check.IsNg() {
			check.Status = status.Ng
			return check
		}
	}

	check := group[0]
	check.Status = status.Ok
	return check
}

func genHealthChecks(docs []bson.M) []health.Check {
	checks := []health.Check{}
	for _, doc := range docs {
		check := genHealthCheck(doc)
		if check.Status == status.Checking {
			continue
		}

		checks = append(checks, check)
	}

	return checks
}

func genHealthCheck(doc bson.M) health.Check {
	healthCheck := health.Check{
		Time:     time.RFC3339ZNano(eventTime(doc)),
		Hostname: parseNode(doc),
		Status:   parseHealthResult(doc),
	}

	syncStatusDetails(doc, &healthCheck)
	return healthCheck
}

func syncStatusDetails(doc bson.M, check *health.Check) {
	if !check.IsNg() {
		return
	}

	check.Error = &health.Error{
		Type:        fmt.Sprintf("%s failure", eventText(doc, "component")),
		Reason:      eventText(doc, "description"),
		Description: fmt.Sprintf("there's a failure was detected from node %s, please see the detail or log to know more", eventText(doc, "node")),
		Details:     strings.ReplaceAll(eventText(doc, "detail"), ";", "\n"),
		Nodes:       parseNodes(doc),
		Log:         eventText(doc, "log"),
	}
}

func parseHealthResult(doc bson.M) string {
	desc, ok := doc["description"].(string)
	if !ok {
		return status.Ng
	}

	return desc
}

func syncServiceHealth(services *[]services.Service) {
	for s, service := range *services {
		service.SetOk()

		for m, module := range service.Modules {
			check, err := getLastModuleCheck(module.Name)
			if err != nil {
				continue
			}

			module.SetOk()
			if check != nil && check.IsNg() {
				module.SetUnhealthyStatus()
				service.ConvergeUnhealthyStatus(module.Name)
			}

			service.Modules[m] = module
		}

		(*services)[s] = service
	}
}

func genHealthSummary(services []services.Service) Health {
	health := Health{Services: services}
	health.Overall = &Overall{Status: status.Health{Current: status.Ok}}
	syncUnhealthStatus(&health, services)
	syncRepairingStatus(&health, &services)
	return health
}

func syncUnhealthStatus(health *Health, services []services.Service) {
	for _, service := range services {
		if service.IsStatusOk() {
			continue
		}

		health.Status.Current = status.Ng
		if health.Status.Description == "" {
			health.Status.Description = fmt.Sprintf("%s %s", service.Name, service.Status.Description)
		} else {
			health.Status.Description += fmt.Sprintf(", %s %s", service.Name, service.Status.Description)
		}
	}
}

func syncRepairingStatus(health *Health, services *[]services.Service) {
	if !IsRepairing() {
		return
	}

	info, err := GetRepairingInfo()
	if err != nil {
		return
	}

	for s, service := range *services {
		for m, module := range service.Modules {
			if module.Name != info.Service {
				continue
			}

			module.SetRepairingStatus()
			service.Modules[m] = module
			service.SetRepairingStatus(*info)
			health.SetRepairingStatus(service)
		}

		(*services)[s] = service
	}
}

func parseNodes(doc bson.M) []string {
	node, ok := doc["node"].(string)
	if !ok {
		return []string{}
	}

	return []string{node}
}

func parseNode(doc bson.M) string {
	node, ok := doc["node"].(string)
	if !ok {
		return "unknown"
	}

	return node
}

// note:
// in COS's current design, the return code of under repairing is 0
// and in the exec.command, the err will be nil when return code is 0
// so that's why we use err == nil to identify if cos is repairing
func isRepairingCode(err error) bool {
	if err == nil {
		return true
	}

	result, ok := err.(*exec.ExitError)
	if !ok {
		return false
	}

	return result.ExitCode() == repairingCode
}
