package controller

import (
	"context"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

func runWebSamples(ctx context.Context, d webDataDeps) {
	for ctx.Err() == nil {
		if err := sampleWebFleet(ctx, d); err != nil && ctx.Err() == nil && d.logger != nil {
			d.logger.Warn("failed to record web samples", "error", err)
		}
		now := d.time()
		timer := time.NewTimer(now.Truncate(time.Minute).Add(time.Minute).Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func sampleWebFleet(ctx context.Context, d webDataDeps) error {
	fleet, err := readWebFleet(ctx, d)
	if err != nil {
		return err
	}
	alloc, err := d.store.Read.WebScaleSetAllocations(ctx)
	if err != nil {
		return err
	}
	bySet := make(map[string]db.WebScaleSetAllocationsRow, len(alloc))
	for _, a := range alloc {
		bySet[a.ScaleSet] = a
	}
	now := d.time()
	at := now.Truncate(time.Minute).UnixMilli()
	retention := 14 * 24 * time.Hour
	if d.sampleRetention != nil {
		retention = d.sampleRetention()
	}
	before := now.Add(-retention).UnixMilli()
	return d.store.Tx(ctx, func(q *db.Queries) error {
		for _, s := range fleet.servers {
			if s.LastReport == 0 || now.Sub(time.UnixMilli(s.LastReport)) > readyWithin {
				continue
			}
			availableCPU, availableMemory := int64(s.Capacity.VCPUs), int64(s.Capacity.MemoryMiB)
			usedCPU, usedMemory := int64(s.Allocated.VCPUs), int64(s.Allocated.MemoryMiB)
			u := s.Usage
			if err := q.WebInsertServerSample(ctx, db.WebInsertServerSampleParams{
				ServerID: fleet.serverIDs[s.Name], At: at, CpuPercent: u.CPUPercent, MemoryUsedMiB: u.MemoryUsedMiB,
				DiskFreeGiB: u.DiskFreeGiB, Load1: u.Load1, MicroVMs: u.MicroVMs,
				AllocatableVcpus: &availableCPU, AllocatableMemoryMib: &availableMemory, AllocatedVcpus: &usedCPU, AllocatedMemoryMib: &usedMemory,
			}); err != nil {
				return err
			}
		}
		for _, s := range fleet.scaleSets {
			a := bySet[s.Name]
			memory := a.MemoryMiB + a.MicroVMs*vmOverheadMiB
			if err := q.WebInsertScaleSetSample(ctx, db.WebInsertScaleSetSampleParams{
				ScaleSet: s.Name, At: at, Desired: int64(s.Desired), Pending: s.Phases["pending"], Starting: s.Phases["starting"],
				Idle: s.Phases["idle"], Busy: s.Phases["busy"], AssignedJobs: int64(s.AssignedJobs),
				AllocatedVcpus: &a.VCPUs, AllocatedMemoryMib: &memory,
			}); err != nil {
				return err
			}
		}
		const batch = 2000
		if _, err := q.DeleteServerSamples(ctx, db.DeleteServerSamplesParams{Before: before, Batch: batch}); err != nil {
			return err
		}
		_, err := q.DeleteScaleSetSamples(ctx, db.DeleteScaleSetSamplesParams{Before: before, Batch: batch})
		return err
	})
}
