package lifecycle

import (
	"context"
	"database/sql"
	"net"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"strconv"
)

// RepublishServices prepares and verifies loopback ports on a replacement.
// Gateway continues resolving the old binding until the caller's atomic switch.
func (j *Job) RepublishServices(ctx context.Context) error {
	rows, err := j.DB.ReadDB().QueryContext(ctx, "SELECT id,guest_port FROM services WHERE machine_id=? AND enabled=1 ORDER BY id", j.Op.MachineID)
	if err != nil {
		return err
	}
	var ports []rt.Port
	var ids []string
	for rows.Next() {
		var id string
		var port rt.Port
		if err = rows.Scan(&id, &port.Guest); err != nil {
			rows.Close()
			return err
		}
		port.Protocol = "tcp"
		ports = append(ports, port)
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(ids) == 0 {
		return err
	}
	if err = j.Stage(ctx, "prepare_service_routes", ""); err != nil {
		return err
	}
	err = j.DB.Write(ctx, func(tx *sql.Tx) error {
		next := j.Config.Gateway.BackendRange[0]
		for i, id := range ids {
			host, err := j.AllocateServicePort(ctx, tx, "port_"+j.Op.ID+id, id, ports[i].Guest, next)
			if err != nil {
				return err
			}
			if host == 0 {
				return &Failure{"RESOURCE_EXHAUSTED", "no free service port"}
			}
			ports[i].Host, next = host, int(host)+1
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err = j.Runtime.SetPorts(ctx, j.Binding.RuntimeName, ports); err != nil {
		return err
	}
	o, err := j.Runtime.Observe(ctx, j.Binding.RuntimeName)
	if err != nil {
		return err
	}
	if len(o.Ports) != len(ids) || o.Labels["platform.binding"] != j.Binding.ID {
		return registry.ErrStaleObservation
	}
	seen := map[rt.Port]bool{}
	for _, p := range o.Ports {
		seen[p] = true
	}
	for _, p := range ports {
		if !seen[p] {
			return registry.ErrStaleObservation
		}
	}
	_, err = j.DB.DB().ExecContext(ctx, "UPDATE port_allocations SET state='bound' WHERE binding_id=? AND state='allocated'", j.Binding.ID)
	return err
}

// AllocateServicePort reserves a loopback port in the service writer transaction.
func (j *Job) AllocateServicePort(ctx context.Context, tx *sql.Tx, allocation, service string, guest uint16, start int) (uint16, error) {
	for n := start; n <= j.Config.Gateway.BackendRange[1]; n++ {
		var used bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM port_allocations WHERE protocol='tcp' AND host_port=? AND state!='released')", n).Scan(&used); err != nil {
			return 0, err
		}
		if used {
			continue
		}
		l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(n)))
		if err != nil {
			continue
		}
		l.Close()
		_, err = tx.ExecContext(ctx, "INSERT INTO port_allocations(id,binding_id,service_id,protocol,host_port,guest_port,state) VALUES(?,?,?,'tcp',?,?,'allocated')", allocation, j.Binding.ID, service, n, guest)
		return uint16(n), err
	}
	return 0, nil
}
