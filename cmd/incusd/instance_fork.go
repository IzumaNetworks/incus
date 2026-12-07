package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"

	"github.com/gorilla/mux"

	internalInstance "github.com/lxc/incus/v6/internal/instance"
	"github.com/lxc/incus/v6/internal/server/auth"
	"github.com/lxc/incus/v6/internal/server/db"
	"github.com/lxc/incus/v6/internal/server/db/operationtype"
	"github.com/lxc/incus/v6/internal/server/instance"
	"github.com/lxc/incus/v6/internal/server/operations"
	"github.com/lxc/incus/v6/internal/server/project"
	"github.com/lxc/incus/v6/internal/server/request"
	"github.com/lxc/incus/v6/internal/server/response"
	"github.com/lxc/incus/v6/internal/version"
	"github.com/lxc/incus/v6/shared/api"
)

var instanceForkCmd = APIEndpoint{
	Name: "instanceFork",
	Path: "instances/{name}/fork",

	Post: APIEndpointAction{Handler: instanceForkPost, AccessHandler: allowPermission(auth.ObjectTypeInstance, auth.EntitlementCanEdit, "name")},
}

// swagger:operation POST /1.0/instances/{name}/fork instances instance_fork_post
//
//	Live-fork an instance
//
//	Creates a running copy of a running virtual machine on the same server.
//	The new instance keeps the source's memory and gets its own root volume and private network.
//	Only drivers that support live fork accept the request.
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: body
//	    name: fork
//	    description: InstanceForkPost request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/InstanceForkPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    description: An instance with the new name already exists
//	  "500":
//	    $ref: "#/responses/InternalServerError"
//	  "501":
//	    description: The instance's driver doesn't support live fork
func instanceForkPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	projectName := request.ProjectParam(r)

	name, err := url.PathUnescape(mux.Vars(r)["name"])
	if err != nil {
		return response.SmartError(err)
	}

	if internalInstance.IsSnapshot(name) {
		return response.BadRequest(errors.New("Invalid instance name"))
	}

	// Forward the request to the member that runs the instance.
	resp, err := forwardedResponseIfInstanceIsRemote(s, r, projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	if resp != nil {
		return resp
	}

	req := api.InstanceForkPost{}
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	if req.Name == "" {
		return response.BadRequest(errors.New("The new instance needs a name"))
	}

	err = instance.ValidName(req.Name, false)
	if err != nil {
		return response.BadRequest(err)
	}

	// The fork creates an instance in the source's project.
	err = s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectProject(projectName), auth.EntitlementCanCreateInstances)
	if err != nil {
		return response.SmartError(err)
	}

	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	forker, ok := inst.(instance.Forker)
	if !ok {
		driverName, _ := instance.DriverName(inst.Type(), inst.LocalConfig())
		return response.SmartError(api.StatusErrorf(http.StatusNotImplemented, "Live fork isn't supported by the %q instance driver", driverName))
	}

	if !inst.IsRunning() {
		return response.BadRequest(errors.New("The instance must be running to be forked"))
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		_, err := tx.GetInstanceID(ctx, projectName, req.Name)
		if err == nil {
			return api.StatusErrorf(http.StatusConflict, "Instance %q already exists", req.Name)
		}

		if !response.IsNotFoundError(err) {
			return err
		}

		profiles := make([]string, 0, len(inst.Profiles()))
		for _, p := range inst.Profiles() {
			profiles = append(profiles, p.Name)
		}

		return project.AllowInstanceCreation(tx, projectName, api.InstancesPost{
			Name: req.Name,
			Type: api.InstanceTypeVM,
			InstancePut: api.InstancePut{
				Config:   inst.LocalConfig(),
				Devices:  inst.LocalDevices().CloneNative(),
				Profiles: profiles,
			},
		})
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Cancelling the operation cancels the fork's context and waits for the fork to clean up.
	// A fork that already registered its child can't be cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	var finished sync.WaitGroup
	var forkErr error
	finished.Add(1)

	run := func(op *operations.Operation) error {
		defer finished.Done()

		_, forkErr = forker.Fork(ctx, req.Name, op)
		if forkErr != nil {
			return fmt.Errorf("Failed forking instance: %w", forkErr)
		}

		return nil
	}

	onCancel := func(op *operations.Operation) error {
		cancel()
		finished.Wait()

		if forkErr == nil {
			return errors.New("The fork already completed")
		}

		return nil
	}

	resources := map[string][]api.URL{}
	resources["instances"] = []api.URL{
		*api.NewURL().Path(version.APIVersion, "instances", name),
		*api.NewURL().Path(version.APIVersion, "instances", req.Name),
	}

	op, err := operations.OperationCreate(s, projectName, operations.OperationClassTask, operationtype.InstanceFork, resources, nil, run, onCancel, nil, r)
	if err != nil {
		cancel()
		return response.InternalError(err)
	}

	return operations.OperationResponse(op)
}
