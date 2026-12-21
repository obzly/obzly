package control_plane_repositories

import (
	"errors"

	control_plane_models "obzly/internal/features/control_plane/models"
	"obzly/internal/storage"

	"gorm.io/gorm"
)

type SiteRepository struct{}

func (r *SiteRepository) Create(site *control_plane_models.Site) error {
	return storage.GetDb().Create(site).Error
}

func (r *SiteRepository) GetByID(id string) (*control_plane_models.Site, error) {
	var site control_plane_models.Site
	err := storage.GetDb().Where("id = ?", id).First(&site).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &site, nil
}

func (r *SiteRepository) List() ([]*control_plane_models.Site, error) {
	var sites []*control_plane_models.Site
	err := storage.GetDb().Order("name ASC").Find(&sites).Error
	return sites, err
}

func (r *SiteRepository) Update(site *control_plane_models.Site) error {
	return storage.GetDb().Save(site).Error
}

// CreateReplacing creates the Site and drops the tombstone of the removed
// Site it re-registers.
func (r *SiteRepository) CreateReplacing(site *control_plane_models.Site) error {
	return storage.GetDb().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", site.ID).Delete(&control_plane_models.DeletedSite{}).Error; err != nil {
			return err
		}
		return tx.Create(site).Error
	})
}

// GetTombstone is the removed Site that had id, nil when none.
func (r *SiteRepository) GetTombstone(id string) (*control_plane_models.DeletedSite, error) {
	var tombstone control_plane_models.DeletedSite
	err := storage.GetDb().Where("id = ?", id).First(&tombstone).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &tombstone, nil
}

// DeleteKeepingTombstone is Delete that also records tombstone (replacing an
// older one for the id) in the same transaction.
func (r *SiteRepository) DeleteKeepingTombstone(tombstone *control_plane_models.DeletedSite) error {
	return storage.GetDb().Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(tombstone).Error; err != nil {
			return err
		}
		return deleteSite(tx, tombstone.ID)
	})
}

// Delete removes the Site and its team grants: team_grants.site_id has no
// foreign key (” is the local instance), and a Site re-registered under the
// same id must not inherit them.
func (r *SiteRepository) Delete(id string) error {
	return storage.GetDb().Transaction(func(tx *gorm.DB) error { return deleteSite(tx, id) })
}

func deleteSite(tx *gorm.DB, id string) error {
	if err := tx.Exec("DELETE FROM team_grants WHERE site_id = ?", id).Error; err != nil {
		return err
	}
	return tx.Where("id = ?", id).Delete(&control_plane_models.Site{}).Error
}
