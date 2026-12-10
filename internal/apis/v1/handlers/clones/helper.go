package clones

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/mongo"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/openstack/v2"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/auths/authz"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/clones"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	log "go-micro.dev/v5/logger"
)

// These are variables so tests can stand in for OpenStack and MongoDB.
var (
	resolveCaller = authz.Resolve

	// The endpoints are resolved here, once, so the time limit covers the
	// token lookup and the version discovery.
	newCloud = func(token string) (cloud, error) {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()

		user, err := newUserClients(ctx, token)
		if err != nil {
			return nil, err
		}

		return &openstackCloud{ctx: context.Background(), user: user, admin: openstack.GetGlobalHelper()}, nil
	}

	taskStore = func() store {
		return &mongoStore{mongo: mongo.GetGlobalHelper()}
	}

	startFlow = func(f *flow) {
		go f.run()
	}
)

// callerOf answers the caller, or writes the refusal and answers false.
func callerOf(c *gin.Context) (authz.Caller, bool) {
	caller, err := resolveCaller(c)
	if errors.Is(err, authz.ErrUnavailable) {
		bodies.SetServiceUnavailable(c, err)
		return caller, false
	}

	if err != nil {
		bodies.SetForbidden(c, err)
		return caller, false
	}

	return caller, true
}

func parseRequest(c *gin.Context) (*clones.Request, error) {
	req := &clones.Request{}
	err := c.ShouldBindJSON(req)
	if err != nil {
		return nil, fmt.Errorf("cannot read the clone request(%v)", err)
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return nil, errors.New("the clone needs a name")
	}

	if len(req.Networks) == 0 {
		return nil, errors.New("the clone needs at least one network")
	}

	for _, network := range req.Networks {
		if strings.TrimSpace(network) == "" {
			return nil, errors.New("a network of the clone is empty")
		}
	}

	return req, nil
}

// refuse answers 403 and logs who was refused and why.
func refuse(c *gin.Context, caller authz.Caller, err error) {
	log.Warnf("clones(%s): refused %s for user %s in project %s(%v)", queries.GetReqId(c), c.FullPath(), caller.User, caller.ProjectName, err)
	bodies.SetForbidden(c, err)
}

func newTask(req *clones.Request, serverId string, caller authz.Caller) *clones.Task {
	now := time.Now()
	return &clones.Task{
		Id:             uuid.New().String(),
		SourceServerId: serverId,
		Name:           req.Name,
		Networks:       req.Networks,
		ProjectId:      caller.ProjectId,
		User:           caller.User,
		State:          clones.Processing,
		Step:           clones.Accepted,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}
