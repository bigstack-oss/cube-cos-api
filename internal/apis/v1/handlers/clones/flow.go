package clones

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/clones"
	log "go-micro.dev/v5/logger"
)

const gib = 1 << 30

// flow runs one clone.
type flow struct {
	task   *clones.Task
	source *server
	cloud  cloud
	store  store
	reqId  string

	poll        time.Duration
	diskTimeout time.Duration
	bootTimeout time.Duration
	sleep       func(time.Duration)
	now         func() time.Time
}

func newFlow(task *clones.Task, source *server, c cloud, s store, reqId string) *flow {
	return &flow{
		task:        task,
		source:      source,
		cloud:       c,
		store:       s,
		reqId:       reqId,
		poll:        3 * time.Second,
		diskTimeout: time.Hour,
		bootTimeout: 30 * time.Minute,
		sleep:       time.Sleep,
		now:         time.Now,
	}
}

// disk is a volume of the source server, or its image-backed root.
type disk struct {
	attachment
	root bool
}

func (f *flow) save() {
	f.task.UpdatedAt = f.now()
	err := f.store.save(f.task)
	if err != nil {
		log.Errorf("clones(%s): failed to save clone task %s(%v)", f.reqId, f.task.Id, err)
	}
}

func (f *flow) setStep(step clones.Step) {
	f.task.Step = step
	f.save()
}

func (f *flow) run() {
	defer func() {
		r := recover()
		if r != nil {
			f.fail(fmt.Errorf("the clone stopped unexpectedly(%v)", r))
		}
	}()

	err := f.clone()
	if err != nil {
		f.fail(err)
		return
	}

	f.task.State = clones.Succeeded
	f.setStep(clones.Done)
	log.Infof("clones(%s): cloned server %s to %s", f.reqId, f.task.SourceServerId, f.task.ServerId)
}

func (f *flow) clone() error {
	disks, err := f.readDisks()
	if err != nil {
		return err
	}

	securityGroups, err := f.securityGroups()
	if err != nil {
		return err
	}

	keyName, err := f.keyName()
	if err != nil {
		return err
	}

	f.setStep(clones.Snapshotting)
	sources, err := f.snapshot(disks)
	if err != nil {
		return err
	}

	f.setStep(clones.CreatingVolumes)
	volumes, err := f.createVolumes(sources)
	if err != nil {
		return err
	}

	f.setStep(clones.CreatingPorts)
	ports, err := f.createPorts(securityGroups)
	if err != nil {
		return err
	}

	f.setStep(clones.Booting)
	err = f.boot(disks, volumes, ports, keyName)
	if err != nil {
		return err
	}

	f.setStep(clones.RemovingAddresses)
	for _, p := range ports {
		err = f.cloud.clearAddresses(p)
		if err != nil {
			return err
		}
	}

	f.setStep(clones.RemovingTemporaries)
	f.removeTemporaries()
	return nil
}

// readDisks lists the disks to copy, root first, then the data volumes in
// the order the server has them attached.
func (f *flow) readDisks() ([]disk, error) {
	attachments, err := f.cloud.listAttachments(f.source.id)
	if err != nil {
		return nil, err
	}

	slices.SortFunc(attachments, func(a, b attachment) int {
		if len(a.device) != len(b.device) {
			return len(a.device) - len(b.device)
		}

		return strings.Compare(a.device, b.device)
	})

	if f.source.imageId != "" {
		disks := []disk{{root: true}}
		for _, a := range attachments {
			disks = append(disks, disk{attachment: a})
		}

		return disks, nil
	}

	// The root device name is shown to admins only.
	admin, err := f.cloud.adminServer(f.source.id)
	if err != nil {
		return nil, err
	}

	disks := []disk{}
	for _, a := range attachments {
		if a.device == admin.rootDeviceName {
			disks = append([]disk{{attachment: a, root: true}}, disks...)
			continue
		}

		disks = append(disks, disk{attachment: a})
	}

	if len(disks) == 0 || !disks[0].root {
		return nil, fmt.Errorf("cannot find the root volume of server %s", f.source.id)
	}

	return disks, nil
}

// securityGroups are, by network, the security groups of the source's
// ports on that network, so a rule one NIC allows does not reach the others.
// Nova only names a server's security groups, and names repeat within a
// project.
func (f *flow) securityGroups() (map[string][]string, error) {
	ports, err := f.cloud.listPorts(f.source.id)
	if err != nil {
		return nil, err
	}

	byNetwork := map[string][]string{}
	for _, p := range ports {
		groups := byNetwork[p.networkId]
		if groups == nil {
			groups = []string{}
		}

		for _, group := range p.securityGroups {
			if !slices.Contains(groups, group) {
				groups = append(groups, group)
			}
		}

		byNetwork[p.networkId] = groups
	}

	return byNetwork, nil
}

// keyName keeps the source's key pair when the caller holds one of that
// name; key pairs belong to users, not projects. The clone's disks keep the
// keys the source's guest already has.
func (f *flow) keyName() (string, error) {
	if f.source.keyName == "" {
		return "", nil
	}

	has, err := f.cloud.hasKeypair(f.source.keyName)
	if err != nil || !has {
		return "", err
	}

	return f.source.keyName, nil
}

// temporaryName names the snapshots and images the clone is made from. The
// task id keeps two clones of the same name apart.
func (f *flow) temporaryName() string {
	id := f.task.Id
	if len(id) > 8 {
		id = id[:8]
	}

	return fmt.Sprintf("%s-clone-%s", f.task.Name, id)
}

func (f *flow) volumeName(i int, d disk) string {
	if d.root {
		return fmt.Sprintf("%s-root", f.task.Name)
	}

	return fmt.Sprintf("%s-data-%d", f.task.Name, i)
}

// snapshot copies every disk to a volume snapshot, or for an image-backed
// root to an image, and answers where each disk's volume is created from.
func (f *flow) snapshot(disks []disk) ([]volumeSource, error) {
	if f.source.imageId != "" {
		return f.snapshotImageBacked(disks)
	}

	return f.snapshotVolumeBacked(disks)
}

// snapshotVolumeBacked lets Nova snapshot all volumes at once, quiescing the
// guest when it can. A running guest that cannot quiesce while its image
// asks for quiescing is refused by Nova; then each volume is snapshotted on
// its own, crash-consistent.
func (f *flow) snapshotVolumeBacked(disks []disk) ([]volumeSource, error) {
	imageId, err := f.cloud.createImage(f.source.id, f.temporaryName())
	if err != nil {
		f.recordNovaSnapshots(disks)
	}
	if isQuiesceRefusal(err) {
		log.Warnf("clones(%s): server %s cannot quiesce, snapshotting each volume(%s)", f.reqId, f.source.id, openstackMessage(err))
		return f.snapshotEach(disks)
	}
	if err != nil {
		return nil, err
	}

	f.task.Created.Images = append(f.task.Created.Images, imageId)
	f.save()

	img, err := f.waitImage(imageId)
	if err != nil {
		f.recordNovaSnapshots(disks)
		return nil, err
	}

	// The image's owner can edit its block_device_mapping, so a snapshot
	// it names is recorded, and later deleted, only when it is a snapshot
	// of the source's volumes in the caller's project.
	for _, id := range img.snapshots {
		err = f.checkSnapshot(id, disks)
		if err != nil {
			f.recordNovaSnapshots(disks)
			return nil, err
		}

		f.recordSnapshot(id)
	}

	byVolume := map[string]volumeSource{}
	for _, id := range img.snapshots {
		s, err := f.waitSnapshot(id)
		if err != nil {
			return nil, err
		}

		byVolume[s.volumeId] = volumeSource{snapshotId: id, size: s.size}
	}

	sources := []volumeSource{}
	for i, d := range disks {
		source, found := byVolume[d.volumeId]
		if !found {
			return nil, fmt.Errorf("the snapshot of server %s has no snapshot of volume %s", f.source.id, d.volumeId)
		}

		source.name = f.volumeName(i, d)
		sources = append(sources, source)
	}

	return sources, nil
}

func isSourceVolume(disks []disk, volumeId string) bool {
	return slices.ContainsFunc(disks, func(d disk) bool {
		return d.volumeId != "" && d.volumeId == volumeId
	})
}

func (f *flow) recordSnapshot(id string) {
	if slices.Contains(f.task.Created.Snapshots, id) {
		return
	}

	f.task.Created.Snapshots = append(f.task.Created.Snapshots, id)
	f.save()
}

func (f *flow) checkSnapshot(id string, disks []disk) error {
	s, err := f.cloud.getSnapshot(id)
	if err != nil {
		return err
	}

	if s.projectId != f.task.ProjectId || !isSourceVolume(disks, s.volumeId) {
		return fmt.Errorf("snapshot %s in the image of server %s is not a snapshot of its volumes", id, f.source.id)
	}

	return nil
}

// recordNovaSnapshots records the snapshots Nova made for a snapshot that
// then failed: Nova snapshots the volumes one by one and leaves the ones it
// made when a later step fails. They carry the image's name.
func (f *flow) recordNovaSnapshots(disks []disk) {
	ids, err := f.cloud.findSnapshots(fmt.Sprintf("snapshot for %s", f.temporaryName()))
	if err != nil {
		log.Errorf("clones(%s): failed to look for the snapshots of clone task %s(%v)", f.reqId, f.task.Id, err)
		return
	}

	for _, id := range ids {
		if f.checkSnapshot(id, disks) == nil {
			f.recordSnapshot(id)
		}
	}
}

// snapshotImageBacked snapshots the root to an image and each data volume on
// its own; Nova's image of an image-backed server holds the root only.
func (f *flow) snapshotImageBacked(disks []disk) ([]volumeSource, error) {
	imageId, err := f.cloud.createImage(f.source.id, f.temporaryName())
	if err != nil {
		return nil, err
	}

	f.task.Created.Images = append(f.task.Created.Images, imageId)
	f.save()

	img, err := f.waitImage(imageId)
	if err != nil {
		return nil, err
	}

	size, err := f.rootSize(img)
	if err != nil {
		return nil, err
	}

	data, err := f.snapshotEach(disks[1:])
	if err != nil {
		return nil, err
	}

	for i := range data {
		data[i].name = f.volumeName(i+1, disks[i+1])
	}

	root := volumeSource{name: f.volumeName(0, disks[0]), imageId: imageId, size: size}
	return append([]volumeSource{root}, data...), nil
}

// rootSize is the flavor's root disk, which Nova sized the image-backed root
// by; a flavor without one sizes it by the image.
func (f *flow) rootSize(img *image) (int, error) {
	size, err := f.cloud.flavorDisk(f.source.flavorId)
	if err != nil {
		return 0, err
	}

	if size > 0 {
		return size, nil
	}

	if img.minDisk > 0 {
		return img.minDisk, nil
	}

	return int((img.size + gib - 1) / gib), nil
}

func (f *flow) snapshotEach(disks []disk) ([]volumeSource, error) {
	ids := []string{}
	for _, d := range disks {
		id, err := f.cloud.createSnapshot(d.volumeId, f.temporaryName())
		if err != nil {
			return nil, err
		}

		ids = append(ids, id)
		f.recordSnapshot(id)
	}

	sources := []volumeSource{}
	for i, id := range ids {
		s, err := f.waitSnapshot(id)
		if err != nil {
			return nil, err
		}

		sources = append(sources, volumeSource{name: f.volumeName(i, disks[i]), snapshotId: id, size: s.size})
	}

	return sources, nil
}

func (f *flow) createVolumes(sources []volumeSource) ([]string, error) {
	ids := []string{}
	for _, source := range sources {
		id, err := f.cloud.createVolume(source)
		if err != nil {
			return nil, err
		}

		ids = append(ids, id)
		f.task.Created.Volumes = append(f.task.Created.Volumes, id)
		f.save()
	}

	for _, id := range ids {
		err := f.waitVolume(id)
		if err != nil {
			return nil, err
		}
	}

	return ids, nil
}

// createPorts makes one port on each network, in NIC order. A network the
// source is not on gets the project's default security group. Nova boots a
// server only on ports that have a fixed IP, so the addresses are removed
// once the clone is active.
func (f *flow) createPorts(securityGroups map[string][]string) ([]string, error) {
	ids := []string{}
	for _, network := range f.task.Networks {
		id, err := f.cloud.createPort(network, f.task.Name, securityGroups[network])
		if err != nil {
			return nil, err
		}

		ids = append(ids, id)
		f.task.Created.Ports = append(f.task.Created.Ports, id)
		f.save()
	}

	return ids, nil
}

// boot starts the clone from the new volumes, the root first. The data
// volumes take no boot index and are attached in the order listed. A volume
// goes with the clone when its source went with the source; an image-backed
// root always did.
func (f *flow) boot(disks []disk, volumes, ports []string, keyName string) error {
	spec := serverSpec{
		name:             f.task.Name,
		flavorId:         f.source.flavorId,
		availabilityZone: f.source.availabilityZone,
		keyName:          keyName,
		ports:            ports,
	}

	for i, d := range disks {
		bootIndex := -1
		if d.root {
			bootIndex = 0
		}

		spec.disks = append(spec.disks, bootDisk{
			volumeId:            volumes[i],
			bootIndex:           bootIndex,
			deleteOnTermination: d.deleteOnTermination || (d.root && f.source.imageId != ""),
		})
	}

	id, err := f.cloud.createServer(spec)
	if err != nil {
		return err
	}

	f.task.ServerId = id
	f.task.Created.Server = id
	f.save()

	return f.waitFor(fmt.Sprintf("server %s", id), f.bootTimeout, func() (bool, error) {
		s, err := f.cloud.adminServer(id)
		if err != nil {
			return false, err
		}

		switch s.status {
		case "ACTIVE":
			return true, nil
		case "ERROR":
			return false, fmt.Errorf("server %s failed to boot(%s)", id, s.fault)
		default:
			return false, nil
		}
	})
}

func (f *flow) waitFor(what string, timeout time.Duration, check func() (bool, error)) error {
	deadline := f.now().Add(timeout)
	for {
		done, err := check()
		if err != nil || done {
			return err
		}

		if f.now().After(deadline) {
			return fmt.Errorf("%s is not ready after %s", what, timeout)
		}

		f.sleep(f.poll)
	}
}

func (f *flow) waitImage(id string) (*image, error) {
	var img *image
	err := f.waitFor(fmt.Sprintf("image %s", id), f.diskTimeout, func() (bool, error) {
		var err error
		img, err = f.cloud.getImage(id)
		if err != nil {
			return false, err
		}

		switch img.status {
		case "active":
			return true, nil
		case "queued", "saving", "uploading", "importing":
			return false, nil
		default:
			return false, fmt.Errorf("image %s is %s", id, img.status)
		}
	})

	return img, err
}

func (f *flow) waitSnapshot(id string) (*snapshot, error) {
	var s *snapshot
	err := f.waitFor(fmt.Sprintf("snapshot %s", id), f.diskTimeout, func() (bool, error) {
		var err error
		s, err = f.cloud.getSnapshot(id)
		if err != nil {
			return false, err
		}

		switch s.status {
		case "available":
			return true, nil
		case "creating":
			return false, nil
		default:
			return false, fmt.Errorf("snapshot %s is %s", id, s.status)
		}
	})

	return s, err
}

func (f *flow) waitVolume(id string) error {
	return f.waitFor(fmt.Sprintf("volume %s", id), f.diskTimeout, func() (bool, error) {
		status, err := f.cloud.volumeStatus(id)
		if err != nil {
			return false, err
		}

		switch status {
		case "available":
			return true, nil
		case "creating", "downloading":
			return false, nil
		default:
			return false, fmt.Errorf("volume %s is %s", id, status)
		}
	})
}

// removeTemporaries deletes the snapshots and images the clone was made
// from. The clone is done by then, so what cannot be deleted is reported
// and left for an admin, and the clone stands.
func (f *flow) removeTemporaries() {
	failures := []string{}
	for _, id := range f.task.Created.Snapshots {
		err := f.removeSnapshot(id)
		if err != nil {
			failures = append(failures, fmt.Sprintf("snapshot %s(%s)", id, openstackMessage(err)))
		}
	}

	for _, id := range f.task.Created.Images {
		err := f.ignoreGone(f.cloud.deleteImage(id))
		if err != nil {
			failures = append(failures, fmt.Sprintf("image %s(%s)", id, openstackMessage(err)))
		}
	}

	f.reportLeftovers(failures)
}

func (f *flow) ignoreGone(err error) error {
	if errors.Is(err, errNotFound) {
		return nil
	}

	return err
}

// fail records why the clone failed, then removes what it created, newest
// first. The task stays processing until the removal ends, and keeps the
// step it failed at.
func (f *flow) fail(err error) {
	failedAt := f.task.Step
	f.task.Error = openstackMessage(err)
	log.Errorf("clones(%s): clone task %s failed at %s(%v)", f.reqId, f.task.Id, failedAt, err)

	f.setStep(clones.RollingBack)
	f.rollback()

	f.task.State = clones.Failed
	f.setStep(failedAt)
}

func (f *flow) rollback() {
	failures := []string{}
	note := func(kind, id string, err error) {
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s %s(%s)", kind, id, openstackMessage(err)))
		}
	}

	created := f.task.Created
	if created.Server != "" {
		err := f.removeServer(created.Server)
		note("server", created.Server, err)
		if err == nil {
			f.task.ServerId = ""
		}
	}

	for _, id := range slices.Backward(created.Ports) {
		note("port", id, f.ignoreGone(f.cloud.deletePort(id)))
	}

	for _, id := range slices.Backward(created.Volumes) {
		note("volume", id, f.removeVolume(id))
	}

	for _, id := range slices.Backward(created.Snapshots) {
		note("snapshot", id, f.removeSnapshot(id))
	}

	for _, id := range slices.Backward(created.Images) {
		note("image", id, f.ignoreGone(f.cloud.deleteImage(id)))
	}

	f.reportLeftovers(failures)
}

// removeServer deletes the server and waits until it is gone, so its
// volumes are detached before they are deleted.
func (f *flow) removeServer(id string) error {
	err := f.ignoreGone(f.cloud.deleteServer(id))
	if err != nil {
		return err
	}

	return f.waitFor(fmt.Sprintf("server %s", id), f.bootTimeout, func() (bool, error) {
		_, err := f.cloud.adminServer(id)
		if errors.Is(err, errNotFound) {
			return true, nil
		}

		return false, err
	})
}

// removeVolume waits until the volume settles, since Cinder deletes only a
// volume that is not being created, attached or detached.
func (f *flow) removeVolume(id string) error {
	err := f.waitFor(fmt.Sprintf("volume %s", id), f.diskTimeout, func() (bool, error) {
		status, err := f.cloud.volumeStatus(id)
		if errors.Is(err, errNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}

		return status == "available" || status == "error", nil
	})
	if err != nil {
		return err
	}

	return f.ignoreGone(f.cloud.deleteVolume(id))
}

func (f *flow) removeSnapshot(id string) error {
	err := f.waitFor(fmt.Sprintf("snapshot %s", id), f.diskTimeout, func() (bool, error) {
		s, err := f.cloud.getSnapshot(id)
		if errors.Is(err, errNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}

		return s.status != "creating", nil
	})
	if err != nil {
		return err
	}

	return f.ignoreGone(f.cloud.deleteSnapshot(id))
}

// reportLeftovers keeps what could not be removed in the task, for an admin
// to remove.
func (f *flow) reportLeftovers(failures []string) {
	if len(failures) == 0 {
		return
	}

	f.task.CleanupError = fmt.Sprintf("cannot remove %s", strings.Join(failures, ", "))
	log.Errorf("clones(%s): clone task %s %s", f.reqId, f.task.Id, f.task.CleanupError)
}
