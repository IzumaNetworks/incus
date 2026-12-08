package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
)

// A profile change is checked against every instance using the profile before it is saved. Each
// cluster member checks the instances it holds, because a driver's check can depend on the
// instance's running state on that member.

var internalProfileCheckCmd = APIEndpoint{
	Path: "profile-check",

	Post: APIEndpointAction{Handler: internalProfileCheck, AccessHandler: allowPermission(auth.ObjectTypeServer, auth.EntitlementCanEdit)},
}

// internalProfileCheckPost asks a cluster member whether its instances accept a profile change.
type internalProfileCheckPost struct {
	Project string         `json:"project"`
	Profile string         `json:"profile"`
	Put     api.ProfilePut `json:"put"`
}

// internalProfileCheck runs the profile check for the instances on this member.
func internalProfileCheck(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	req := internalProfileCheckPost{}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	insts, projects, err := getProfileInstancesInfo(r.Context(), s.DB.Cluster, req.Project, req.Profile)
	if err != nil {
		return response.SmartError(err)
	}

	err = checkProfileUpdateInstances(s, insts, projects, req.Project, req.Profile, req.Put)
	if err != nil {
		return response.BadRequest(err)
	}

	return response.EmptySyncResponse
}

// checkProfileUpdateRemoteInstances asks the other cluster members holding instances that use the
// profile whether those instances accept the change. Offline members, and members without the
// check endpoint, are skipped.
func checkProfileUpdateRemoteInstances(ctx context.Context, s *state.State, projectName string, profileName string, insts map[int]db.InstanceArgs, req api.ProfilePut) error {
	if !s.ServerClustered {
		return nil
	}

	memberNames := []string{}
	for _, inst := range insts {
		if inst.Node == "" || inst.Node == s.ServerName || slices.Contains(memberNames, inst.Node) {
			continue
		}

		memberNames = append(memberNames, inst.Node)
	}

	if len(memberNames) == 0 {
		return nil
	}

	var members []db.NodeInfo
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		for _, name := range memberNames {
			member, err := tx.GetNodeByName(ctx, name)
			if err != nil {
				return err
			}

			members = append(members, member)
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, member := range members {
		if member.IsOffline(s.GlobalConfig.OfflineThreshold()) {
			logger.Warn("Skipping profile check on offline cluster member", logger.Ctx{"member": member.Name, "profile": profileName})
			continue
		}

		client, err := cluster.Connect(member.Address, s.Endpoints.NetworkCert(), s.ServerCert(), nil, true)
		if err != nil {
			return fmt.Errorf("Failed connecting to cluster member %q: %w", member.Name, err)
		}

		_, _, err = client.RawQuery("POST", "/internal/profile-check", internalProfileCheckPost{Project: projectName, Profile: profileName, Put: req}, "")
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				logger.Warn("Cluster member can't check profile changes", logger.Ctx{"member": member.Name, "profile": profileName})
				continue
			}

			return fmt.Errorf("Cluster member %q: %w", member.Name, err)
		}
	}

	return nil
}
