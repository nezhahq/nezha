package controller

import (
	"errors"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/service/singleton"
)

var errIncompleteDelete = errors.New("batch contains unavailable resources")

// Keep authorization errors out of the generic database error response.
func batchDeleteError(err error) error {
	if errors.Is(err, errIncompleteDelete) {
		return singleton.Localizer.ErrorT("permission denied")
	}
	return newGormError("%v", err)
}

// deletableRowIDs returns the IDs among ids that the caller may delete,
// read inside the deleting transaction tx: every existing row for an
// administrator, only the caller's own rows for anyone else.
//
// Batch deletes must DELETE exactly these IDs and drop only them from the
// in-memory registries. Their ownership checks run on a snapshot: the
// registries skip IDs they do not hold yet (create handlers commit the row
// before registering it) and a SELECT cannot see a row committed after it.
// An unscoped "DELETE ... WHERE id IN (?)" therefore let a member delete
// another user's freshly created rows by looping over the next IDs.
func deletableRowIDs(tx *gorm.DB, c *gin.Context, table any, ids []uint64) ([]uint64, error) {
	deletable := []uint64{}
	if len(ids) == 0 {
		return deletable, nil
	}
	ids = model.UniqueIDs(ids)
	query := tx.Model(table).Where("id IN (?)", ids)
	if !callerIsAdmin(c) {
		query = query.Where("user_id = ?", getUid(c))
	}
	if err := query.Pluck("id", &deletable).Error; err != nil {
		return nil, err
	}
	// Members must own the entire batch. Check inside the transaction so a
	// missing row and a foreign row give the same response and no partial delete.
	if !callerIsAdmin(c) && len(deletable) != len(ids) {
		return nil, errIncompleteDelete
	}
	return deletable, nil
}
