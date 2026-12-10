package clones

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/auths"
	"github.com/gin-gonic/gin"
	log "go-micro.dev/v5/logger"
)

var (
	Handlers = []apis.Handler{
		{
			Version: apis.V1,
			Method:  http.MethodPost,
			Path:    "/servers/:serverId/clones",
			Func:    cloneServer,
			Access:  apis.AccessHandler,
		},
		{
			Version: apis.V1,
			Method:  http.MethodGet,
			Path:    "/servers/clones/:cloneId",
			Func:    getClone,
		},
	}
)

func cloneServer(c *gin.Context) {
	reqId := queries.GetReqId(c)
	caller, ok := callerOf(c)
	if !ok {
		return
	}

	// The clone is created with the caller's own token, which only an
	// OpenStack caller sends.
	if c.GetString("authType") != auths.Openstack || caller.ProjectId == "" {
		refuse(c, caller, errors.New("cloning a server needs a project-scoped openstack token"))
		return
	}

	req, err := parseRequest(c)
	if err != nil {
		bodies.SetBadRequest(c, err, nil)
		return
	}

	serverId := c.Param("serverId")
	cl, err := newCloud(c.GetHeader("X-Auth-Token"))
	if err != nil {
		log.Errorf("clones(%s): failed to reach openstack as user %s(%v)", reqId, caller.User, err)
		bodies.SetInternalServerError(c, err)
		return
	}

	source, err := cl.getServer(serverId)
	if errors.Is(err, errNotFound) {
		bodies.SetNotFound(c, fmt.Errorf("server %s is not found", serverId))
		return
	}
	if err != nil {
		log.Errorf("clones(%s): failed to get server %s(%v)", reqId, serverId, err)
		bodies.SetInternalServerError(c, errors.New(openstackMessage(err)))
		return
	}

	if source.projectId != caller.ProjectId {
		refuse(c, caller, fmt.Errorf("server %s is not in project %s", serverId, caller.ProjectName))
		return
	}

	if source.status != "ACTIVE" && source.status != "SHUTOFF" {
		bodies.SetConflict(c, fmt.Errorf("server %s is %s; only ACTIVE or SHUTOFF servers are cloned", serverId, source.status))
		return
	}

	task := newTask(req, serverId, caller)
	s := taskStore()
	err = s.save(task)
	if err != nil {
		log.Errorf("clones(%s): failed to save clone task(%v)", reqId, err)
		bodies.SetInternalServerError(c, err)
		return
	}

	log.Infof("clones(%s): user %s clones server %s as %s(task %s)", reqId, caller.User, serverId, req.Name, task.Id)
	startFlow(newFlow(task, source, cl, s, reqId))
	bodies.SetAcceptedWithData(c, "the clone is accepted and under processing", gin.H{"id": task.Id})
}

// getClone answers a task to its own project only, and as not found
// otherwise, so the answer does not tell whether a task id exists.
func getClone(c *gin.Context) {
	reqId := queries.GetReqId(c)
	caller, ok := callerOf(c)
	if !ok {
		return
	}

	id := c.Param("cloneId")
	task, err := taskStore().get(id)
	if errors.Is(err, errNotFound) {
		bodies.SetNotFound(c, fmt.Errorf("clone %s is not found", id))
		return
	}
	if err != nil {
		log.Errorf("clones(%s): failed to get clone task %s(%v)", reqId, id, err)
		bodies.SetInternalServerError(c, err)
		return
	}

	if !caller.IsAdmin && (caller.ProjectId == "" || caller.ProjectId != task.ProjectId) {
		bodies.SetNotFound(c, fmt.Errorf("clone %s is not found", id))
		return
	}

	bodies.SetOk(c, "fetch the clone successfully", task)
}
