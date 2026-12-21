// Package savedviews keeps named Cost Explorer and Posture Trends views per user: private, or
// shared read-only with one organization (docs/CLOUD_COST_POSTURE.md "Views"). A view spans
// every site and project the reader can see, so its audience is an organization, not a project.
// A user in no organization counts as the Default organization's (every user was put in it
// when organizations came), so a single-organization install shares with everyone, as before.
package savedviews

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"
)

const (
	KindCost    = "cost"
	KindPosture = "posture"

	maxStateBytes   = 16 << 10
	maxNameLength   = 60
	maxViewsPerUser = 100
)

const defaultOrgSlug = "default"

var (
	ErrNotFound  = errors.New("view not found")
	ErrForbidden = errors.New("only its owner can change a view; save a copy instead")
)

type savedView struct {
	ID        uuid.UUID       `gorm:"column:id;primaryKey"`
	OwnerID   uuid.UUID       `gorm:"column:owner_id"`
	Kind      string          `gorm:"column:kind"`
	Name      string          `gorm:"column:name"`
	Shared    bool            `gorm:"column:shared"`
	State     json.RawMessage `gorm:"column:state;type:jsonb"`
	OrgID     *uuid.UUID      `gorm:"column:org_id"`
	CreatedAt time.Time       `gorm:"column:created_at"`
	UpdatedAt time.Time       `gorm:"column:updated_at"`
}

func (savedView) TableName() string { return "saved_views" }

type defaultView struct {
	UserID uuid.UUID `gorm:"column:user_id;primaryKey"`
	Kind   string    `gorm:"column:kind;primaryKey"`
	ViewID uuid.UUID `gorm:"column:view_id"`
}

func (defaultView) TableName() string { return "user_default_views" }

// ViewDTO is a view as its reader sees it; Mine says whether they may change it.
type ViewDTO struct {
	ID        uuid.UUID       `json:"id"`
	Kind      string          `json:"kind"`
	Name      string          `json:"name"`
	Shared    bool            `json:"shared"`
	State     json.RawMessage `json:"state"     swaggertype:"object"`
	Owner     string          `json:"owner"`
	Mine      bool            `json:"mine"`
	UpdatedAt time.Time       `json:"updatedAt"`
	// OrgID and OrgName: the organization a shared view is shared with.
	OrgID   *uuid.UUID `json:"orgId,omitempty"`
	OrgName string     `json:"orgName,omitempty"`
}

// ViewList is every view a user can open, theirs first, their default, and
// the organizations they can share a view with.
type ViewList struct {
	Views     []ViewDTO   `json:"views"`
	DefaultID *uuid.UUID  `json:"defaultId"`
	ShareOrgs []OrgOption `json:"shareOrgs"`
}

type OrgOption struct {
	ID   uuid.UUID `json:"id"   gorm:"column:id"`
	Name string    `json:"name" gorm:"column:name"`
}

type ViewRequest struct {
	Kind   string          `json:"kind"`
	Name   string          `json:"name"`
	Shared bool            `json:"shared"`
	State  json.RawMessage `json:"state"  swaggertype:"object"`
	// OrgID: the organization to share with; needed only for a user in several.
	OrgID *uuid.UUID `json:"orgId,omitempty"`
}

type DefaultRequest struct {
	Kind string `json:"kind"`
	// ViewID nil clears the default.
	ViewID *uuid.UUID `json:"viewId"`
}

type Service struct {
	now func() time.Time
}

func (s *Service) List(user *users_models.User, kind string) (*ViewList, error) {
	if err := checkKind(kind); err != nil {
		return nil, err
	}
	orgs, err := audienceOrgs(user.ID)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID         uuid.UUID
		OwnerID    uuid.UUID
		Kind       string
		Name       string
		Shared     bool
		State      string
		OrgID      *uuid.UUID
		UpdatedAt  time.Time
		OwnerEmail string
		OwnerName  string
		OrgName    string
	}
	err = storage.GetDb().Table("saved_views v").
		Select("v.*, u.email AS owner_email, u.name AS owner_name, COALESCE(o.name, '') AS org_name").
		Joins("JOIN users u ON u.id = v.owner_id").
		Joins("LEFT JOIN organizations o ON o.id = v.org_id").
		Where("v.kind = ? AND (v.owner_id = ? OR (v.shared AND v.org_id IN ?))", kind, user.ID, idsOf(orgs)).
		Order(clause.Expr{SQL: "v.owner_id = ? DESC, lower(v.name)", Vars: []any{user.ID}}).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	list := &ViewList{Views: make([]ViewDTO, 0, len(rows)), ShareOrgs: orgs}
	for _, row := range rows {
		owner := row.OwnerName
		if owner == "" {
			owner = row.OwnerEmail
		}
		view := savedView{ID: row.ID, OwnerID: row.OwnerID, Kind: row.Kind, Name: row.Name, Shared: row.Shared,
			State: json.RawMessage(row.State), OrgID: row.OrgID, UpdatedAt: row.UpdatedAt}
		list.Views = append(list.Views, dto(view, owner, row.OrgName, row.OwnerID == user.ID))
	}
	var defaults []defaultView
	if err := storage.GetDb().Where("user_id = ? AND kind = ?", user.ID, kind).Find(&defaults).Error; err != nil {
		return nil, err
	}
	// A default the user can no longer see (unshared, moved to another organization) opens nothing.
	if len(defaults) == 1 && slices.ContainsFunc(list.Views, func(view ViewDTO) bool {
		return view.ID == defaults[0].ViewID
	}) {
		list.DefaultID = &defaults[0].ViewID
	}
	return list, nil
}

func (s *Service) Create(user *users_models.User, request ViewRequest) (*ViewDTO, error) {
	view, err := viewFrom(request)
	if err != nil {
		return nil, err
	}
	org, err := shareTarget(user, view.Shared, request.OrgID, nil)
	if err != nil {
		return nil, err
	}
	view.OrgID = idOf(org)
	var count int64
	if err := storage.GetDb().Model(&savedView{}).Where("owner_id = ?", user.ID).Count(&count).Error; err != nil {
		return nil, err
	}
	if count >= maxViewsPerUser {
		return nil, fmt.Errorf("you can keep at most %d views", maxViewsPerUser)
	}
	view.ID, view.OwnerID, view.CreatedAt, view.UpdatedAt = uuid.New(), user.ID, s.now(), s.now()
	if err := storage.GetDb().Create(view).Error; err != nil {
		return nil, duplicate(err, view.Name)
	}
	result := dto(*view, ownerName(user), nameOf(org), true)
	return &result, nil
}

func (s *Service) Update(user *users_models.User, id uuid.UUID, request ViewRequest) (*ViewDTO, error) {
	existing, err := s.ownView(user, id)
	if err != nil {
		return nil, err
	}
	request.Kind = existing.Kind
	view, err := viewFrom(request)
	if err != nil {
		return nil, err
	}
	org, err := shareTarget(user, view.Shared, request.OrgID, existing.OrgID)
	if err != nil {
		return nil, err
	}
	view.OrgID = idOf(org)
	err = storage.GetDb().Model(&savedView{}).Where("id = ?", id).Updates(map[string]any{
		"name": view.Name, "shared": view.Shared, "state": string(view.State), "org_id": view.OrgID,
		"updated_at": s.now(),
	}).Error
	if err != nil {
		return nil, duplicate(err, view.Name)
	}
	view.ID, view.OwnerID, view.UpdatedAt = id, user.ID, s.now()
	result := dto(*view, ownerName(user), nameOf(org), true)
	return &result, nil
}

func (s *Service) Delete(user *users_models.User, id uuid.UUID) error {
	if _, err := s.ownView(user, id); err != nil {
		return err
	}
	return storage.GetDb().Delete(&savedView{}, "id = ?", id).Error
}

// SetDefault opens kind's tab with the view (one the user can see), or with none.
func (s *Service) SetDefault(user *users_models.User, request DefaultRequest) (*ViewList, error) {
	if err := checkKind(request.Kind); err != nil {
		return nil, err
	}
	db := storage.GetDb()
	if request.ViewID == nil {
		if err := db.Where("user_id = ? AND kind = ?", user.ID, request.Kind).Delete(&defaultView{}).Error; err != nil {
			return nil, err
		}
		return s.List(user, request.Kind)
	}
	orgs, err := audienceOrgs(user.ID)
	if err != nil {
		return nil, err
	}
	var view savedView
	err = db.Where("id = ? AND kind = ? AND (owner_id = ? OR (shared AND org_id IN ?))",
		*request.ViewID, request.Kind, user.ID, idsOf(orgs)).First(&view).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	err = db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "user_id"}, {Name: "kind"}},
		DoUpdates: clause.AssignmentColumns([]string{"view_id"}),
	}).Create(&defaultView{UserID: user.ID, Kind: request.Kind, ViewID: view.ID}).Error
	if err != nil {
		return nil, err
	}
	return s.List(user, request.Kind)
}

func (s *Service) ownView(user *users_models.User, id uuid.UUID) (*savedView, error) {
	var view savedView
	err := storage.GetDb().Where("id = ?", id).First(&view).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if view.OwnerID != user.ID {
		orgs, err := audienceOrgs(user.ID)
		if err != nil {
			return nil, err
		}
		if !view.Shared || view.OrgID == nil || !slices.Contains(idsOf(orgs), *view.OrgID) {
			return nil, ErrNotFound
		}
		return nil, ErrForbidden
	}
	return &view, nil
}

// audienceOrgs are the organizations whose shared views user sees and can
// share with: those they are an active member of; one in no organization
// counts as the Default organization's.
func audienceOrgs(userID uuid.UUID) ([]OrgOption, error) {
	var memberships int64
	if err := storage.GetDb().Table("organization_memberships").Where("user_id = ?", userID).
		Count(&memberships).Error; err != nil {
		return nil, err
	}
	orgs := []OrgOption{}
	query := storage.GetDb().Table("organizations o").Select("o.id, o.name").Order("o.name")
	if memberships == 0 {
		query = query.Where("o.slug = ?", defaultOrgSlug)
	} else {
		query = query.Joins("JOIN organization_memberships m ON m.org_id = o.id").
			Where("m.user_id = ? AND NOT m.suspended", userID)
	}
	if err := query.Scan(&orgs).Error; err != nil {
		return nil, err
	}
	return orgs, nil
}

// shareTarget is the organization a view is shared with: none when it isn't
// shared; else requested, or current, or the user's only organization.
func shareTarget(user *users_models.User, shared bool, requested, current *uuid.UUID) (*OrgOption, error) {
	if !shared {
		return nil, nil
	}
	orgs, err := audienceOrgs(user.ID)
	if err != nil {
		return nil, err
	}
	find := func(id *uuid.UUID) *OrgOption {
		for i := range orgs {
			if id != nil && orgs[i].ID == *id {
				return &orgs[i]
			}
		}
		return nil
	}
	switch {
	case requested != nil:
		if org := find(requested); org != nil {
			return org, nil
		}
		return nil, errors.New("you can share a view only with an organization you belong to")
	case find(current) != nil:
		return find(current), nil
	case len(orgs) == 1:
		return &orgs[0], nil
	case len(orgs) == 0:
		return nil, errors.New("you belong to no organization to share this view with")
	default:
		return nil, errors.New("choose the organization to share this view with")
	}
}

func idsOf(orgs []OrgOption) []uuid.UUID {
	ids := make([]uuid.UUID, len(orgs))
	for i, org := range orgs {
		ids[i] = org.ID
	}
	return ids
}

func idOf(org *OrgOption) *uuid.UUID {
	if org == nil {
		return nil
	}
	return &org.ID
}

func nameOf(org *OrgOption) string {
	if org == nil {
		return ""
	}
	return org.Name
}

func viewFrom(request ViewRequest) (*savedView, error) {
	if err := checkKind(request.Kind); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(request.Name)
	if name == "" || len(name) > maxNameLength {
		return nil, fmt.Errorf("a view's name is 1 to %d characters", maxNameLength)
	}
	if len(request.State) == 0 || len(request.State) > maxStateBytes {
		return nil, errors.New("a view's state is a JSON object of up to 16 KB")
	}
	var object map[string]any
	if json.Unmarshal(request.State, &object) != nil {
		return nil, errors.New("a view's state is a JSON object")
	}
	return &savedView{Kind: request.Kind, Name: name, Shared: request.Shared, State: request.State}, nil
}

func checkKind(kind string) error {
	if kind != KindCost && kind != KindPosture {
		return errors.New("kind must be cost or posture")
	}
	return nil
}

func dto(view savedView, owner, orgName string, mine bool) ViewDTO {
	return ViewDTO{ID: view.ID, Kind: view.Kind, Name: view.Name, Shared: view.Shared, State: view.State,
		Owner: owner, Mine: mine, UpdatedAt: view.UpdatedAt, OrgID: view.OrgID, OrgName: orgName}
}

func ownerName(user *users_models.User) string {
	if user.Name != "" {
		return user.Name
	}
	return user.Email
}

func duplicate(err error, name string) error {
	if err != nil && strings.Contains(err.Error(), "SQLSTATE 23505") {
		return fmt.Errorf("you already have a view named %q", name)
	}
	return err
}
