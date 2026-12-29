package system_healthcheck

import (
	"errors"

	"obzly/internal/config"
	"obzly/internal/features/disk"
)

var errShuttingDown = errors.New("shutting down")

type HealthcheckService struct {
	diskService *disk.DiskService
	database    *databaseCheck
}

// IsHealthy is for people, uptime monitors and a control plane's Site status:
// it also fails while Postgres doesn't answer.
func (s *HealthcheckService) IsHealthy() error {
	if err := s.checkDisk(); err != nil {
		return err
	}
	return s.database.check()
}

// IsReady fails as soon as a shutdown signal arrives, before any dependency
// check, so a draining replica leaves the load balancer first.
//
// It leaves Postgres out on purpose: every replica shares it, so an outage would
// take them all out of the load balancer at once, although ingest goes on with
// the keys and projects cached in Valkey and the ingest buffer.
func (s *HealthcheckService) IsReady() error {
	if config.IsShouldShutdown() {
		return errShuttingDown
	}
	return s.checkDisk()
}

func (s *HealthcheckService) checkDisk() error {
	diskUsage, err := s.diskService.GetDiskUsage()
	if err != nil {
		return errors.New("cannot get disk usage")
	}
	if float64(diskUsage.UsedSpaceBytes) >= float64(diskUsage.TotalSpaceBytes)*0.95 {
		return errors.New("more than 95% of the disk is used")
	}
	return nil
}
