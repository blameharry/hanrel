package runtime

import (
	"context"
	"fmt"
	"slices"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// ConnectNetwork puts container name on a bridge network too, where it answers
// to aliases. One that is there with all of them is left alone; with fewer it
// is connected anew, which cuts its connections there.
func (r *Runtime) ConnectNetwork(ctx context.Context, name, networkName string, aliases ...string) error {
	if err := r.checkBridge(ctx, networkName); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	res, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect container: %w", err)
	}
	if res.Container.Config == nil || res.Container.Config.Labels["hanrel"] != "1" {
		return fmt.Errorf("refusing to connect container %s: it lacks the label hanrel=1", name)
	}
	if ns := res.Container.NetworkSettings; ns != nil && ns.Networks[networkName] != nil {
		has := ns.Networks[networkName].Aliases
		if !slices.ContainsFunc(aliases, func(a string) bool { return !slices.Contains(has, a) }) {
			return nil
		}
		if err := r.DisconnectNetwork(ctx, name, networkName); err != nil {
			return err
		}
	}
	if _, err := r.cli.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{Container: name, EndpointConfig: &network.EndpointSettings{Aliases: aliases}}); err != nil {
		return fmt.Errorf("connect to network %s: %w", networkName, err)
	}
	return nil
}

// DisconnectNetwork takes container name off a network. A missing container or
// network, or one it is not on, is not an error.
func (r *Runtime) DisconnectNetwork(ctx context.Context, name, networkName string) error {
	res, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect container: %w", err)
	}
	if ns := res.Container.NetworkSettings; ns == nil || ns.Networks[networkName] == nil {
		return nil
	}
	if _, err := r.cli.NetworkDisconnect(ctx, networkName, client.NetworkDisconnectOptions{Container: name}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("disconnect from network %s: %w", networkName, err)
	}
	return nil
}
