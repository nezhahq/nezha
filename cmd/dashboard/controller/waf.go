package controller

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/utils"
	"github.com/nezhahq/nezha/service/singleton"
)

// List blocked addresses
// @Summary List blocked addresses
// @Security BearerAuth
// @Schemes
// @Description List server
// @Tags auth required
// @Param limit query uint false "Page limit"
// @Param offset query uint false "Page offset"
// @Produce json
// @Success 200 {object} model.PaginatedResponse[[]model.WAFApiMock, model.WAFApiMock]
// @Router /waf [get]
func listBlockedAddress(c *gin.Context) (*model.Value[[]*model.WAFApiMock], error) {
	limit, err := strconv.Atoi(c.Query("limit"))
	if err != nil || limit < 1 {
		limit = 25
	}

	offset, err := strconv.Atoi(c.Query("offset"))
	if err != nil || offset < 0 {
		offset = 0
	}

	groups, total, err := model.ListWAFBlockRecordGroups(singleton.DB, limit, offset)
	if err != nil {
		return nil, err
	}

	value := make([]*model.WAFApiMock, 0, len(groups))
	for _, group := range groups {
		entry := &model.WAFApiMock{
			IP:              model.WAFRangeString(group.Range),
			BlockIdentifier: group.BlockIdentifier,
			BlockReason:     group.BlockReason,
			BlockTimestamp:  group.BlockTimestamp,
			Count:           group.Count,
		}
		// A range block can cover an entry whose own failures have expired.
		status, err := model.GetWAFBlockStatus(singleton.DB, group.Range.Addr().String())
		if err != nil {
			return nil, err
		}
		if status.Blocked() {
			entry.BlockedRange = model.WAFRangeString(status.Range)
			entry.BlockedUntil = status.Until
		}
		value = append(value, entry)
	}

	return &model.Value[[]*model.WAFApiMock]{
		Value: value,
		Pagination: model.Pagination{
			Offset: offset,
			Limit:  limit,
			Total:  total,
		},
	}, nil
}

// Batch delete blocked addresses
// @Summary Edit server
// @Security BearerAuth
// @Schemes
// @Description Edit server
// @Tags admin required
// @Accept json
// @Param request body []string true "addresses or prefixes to unblock; an IPv6 address unblocks its /64"
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /batch-delete/waf [patch]
func batchDeleteBlockedAddress(c *gin.Context) (any, error) {
	var list []string
	if err := c.ShouldBindJSON(&list); err != nil {
		return nil, err
	}

	if err := model.BatchUnblockIP(singleton.DB, utils.Unique(list)); err != nil {
		return nil, newGormError("%v", err)
	}

	return nil, nil
}
