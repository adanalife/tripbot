// Package bedprefs persists the radio station each platform is tuned to in
// Postgres, so a restart returns to it instead of the default station.
//
// It lives apart from pkg/obs/beds so the bed store and its tests stay off the
// database; cmd/tripbot wires the two together.
package bedprefs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type prefsRow struct {
	Platform  string    `gorm:"primaryKey;column:platform"`
	Station   string    `gorm:"column:station"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

func (prefsRow) TableName() string { return "background_audio_prefs" }

// Store reads and writes per-platform background-audio preferences.
type Store struct {
	db *gorm.DB
}

func New(db *gorm.DB) *Store { return &Store{db: db} }

// Station returns platform's saved station, or "" when none was ever saved.
func (s *Store) Station(ctx context.Context, platform string) (string, error) {
	var row prefsRow
	err := s.db.WithContext(ctx).Where("platform = ?", platform).Take(&row).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", fmt.Errorf("load the radio station for %s: %w", platform, err)
	}
	return row.Station, nil
}

// SaveStation upserts platform's station.
func (s *Store) SaveStation(ctx context.Context, platform, station string) error {
	row := prefsRow{Platform: platform, Station: station, UpdatedAt: time.Now().UTC()}
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "platform"}},
		DoUpdates: clause.AssignmentColumns([]string{"station", "updated_at"}),
	}).Create(&row).Error
	if err != nil {
		return fmt.Errorf("save the radio station for %s: %w", platform, err)
	}
	return nil
}
