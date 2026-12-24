package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/operationtype"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/drivers"
	"github.com/lxc/incus/v7/internal/server/operations"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/validate"
)

var instanceGroupsCmd = APIEndpoint{
	Name: "instanceGroups",
	Path: "instance-groups",
	Post: APIEndpointAction{Handler: instanceGroupsPost, AccessHandler: allowAuthenticated},
}

func validateInstanceGroupPost(req api.InstanceGroupPost) error {
	err := validate.IsHostname(req.Name)
	if err != nil {
		return fmt.Errorf("Invalid group name: %w", err)
	}

	var names []string
	switch req.Action {
	case "prepare":
		if len(req.Members) == 0 || req.Source != "" || len(req.Children) > 0 {
			return errors.New("Prepare requires member instance names and accepts no source group or child names")
		}

		names = req.Members
	case "fork":
		err := validate.IsHostname(req.Source)
		if err != nil {
			return fmt.Errorf("Invalid source group name: %w", err)
		}

		if req.Source == req.Name {
			return errors.New("Source and child groups must have different names")
		}

		if len(req.Children) == 0 || len(req.Members) > 0 {
			return errors.New("Fork requires child instance names and accepts no member names")
		}

		names = req.Children
	case "delete":
		if req.Source != "" || len(req.Members) > 0 || len(req.Children) > 0 {
			return errors.New("Delete accepts only the group name")
		}
	default:
		return fmt.Errorf("Unknown group action %q", req.Action)
	}

	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		err := instance.ValidName(name, false)
		if err != nil {
			return err
		}

		if _, exists := seen[name]; exists {
			return fmt.Errorf("Duplicate instance name %q", name)
		}

		seen[name] = struct{}{}
	}

	return nil
}

// swagger:operation POST /1.0/instance-groups instances instance_groups_post
//
//	Manage a VM fork group
//
//	Prepare stopped VMs on one member, fork a prepared group, or delete a group.
//	Each child VM has its own writable root volume. The children share an isolated network.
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
//	  - in: query
//	    name: target
//	    description: Cluster member name (required on a cluster)
//	    type: string
//	  - in: body
//	    name: group
//	    description: InstanceGroupPost request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/InstanceGroupPost"
//	responses:
//	  "202":
//	    $ref: "#/responses/Operation"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceGroupsPost(d *Daemon, r *http.Request) response.Response {
	<-d.waitReady.Done()
	s := d.State()
	projectName := request.ProjectParam(r)
	err := s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectProject(projectName), auth.EntitlementCanView)
	if err != nil {
		return response.SmartError(err)
	}

	target := request.QueryParam(r, "target")
	if s.ServerClustered {
		if target == "" || strings.HasPrefix(target, "@") {
			return response.BadRequest(errors.New("Specify the cluster member that owns the group with target"))
		}

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			record, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
			if err != nil {
				return err
			}

			p, err := record.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			members, err := tx.GetNodes(ctx)
			if err != nil {
				return err
			}

			_, _, err = project.CheckTarget(ctx, s.Authorizer, r, tx, p, target, members)
			return err
		})
		if err != nil {
			return response.SmartError(err)
		}

		resp := forwardedResponseIfTargetIsRemote(s, r)
		if resp != nil {
			return resp
		}
	} else if target != "" {
		return response.BadRequest(errors.New("Target only allowed when clustered"))
	}

	var req api.InstanceGroupPost
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	err = validateInstanceGroupPost(req)
	if err != nil {
		return response.BadRequest(err)
	}

	if req.Action != "delete" && s.ServerClustered && s.DB.Cluster.LocalNodeIsEvacuated() {
		return response.Forbidden(errors.New("Cluster member is evacuated"))
	}

	if req.Action == "fork" {
		err := s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectProject(projectName), auth.EntitlementCanCreateInstances)
		if err != nil {
			return response.SmartError(err)
		}
	}

	// The operation outlives this HTTP handler. Keep the original caller's authorization context.
	authRequest := r.Clone(context.WithoutCancel(r.Context()))
	check := func(name string, entitlement auth.Entitlement) error {
		return s.Authorizer.CheckPermission(authRequest.Context(), authRequest, auth.ObjectInstance(projectName, name), entitlement)
	}

	resources := map[string][]api.URL{}
	opType := operationtype.InstanceFork
	switch req.Action {
	case "prepare":
		opType = operationtype.InstanceStart
		for _, name := range req.Members {
			err := check(name, auth.EntitlementCanEdit)
			if err != nil {
				return response.SmartError(err)
			}

			err = check(name, auth.EntitlementCanUpdateState)
			if err != nil {
				return response.SmartError(err)
			}

			resources["instances"] = append(resources["instances"], *api.NewURL().Path(version.APIVersion, "instances", name).Project(projectName))
		}
	case "fork":
		for _, name := range req.Children {
			resources["instances"] = append(resources["instances"], *api.NewURL().Path(version.APIVersion, "instances", name).Project(projectName))
		}
	case "delete":
		opType = operationtype.InstanceDelete
	}

	run := func(op *operations.Operation) error {
		return drivers.K7dGroupOperation(s, projectName, req, op, check)
	}

	op, err := operations.OperationCreate(s, projectName, operations.OperationClassTask, opType, resources, nil, run, nil, nil, r)
	if err != nil {
		return response.SmartError(err)
	}

	return operations.OperationResponse(op)
}
