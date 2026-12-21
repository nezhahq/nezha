package model

type ServerGroupServer struct {
	Common
	ServerGroupId uint64 `json:"server_group_id" gorm:"uniqueIndex:idx_server_group_server"`
	ServerId      uint64 `json:"server_id" gorm:"uniqueIndex:idx_server_group_server"`
}

func (row *ServerGroupServer) InForce(server *Server) bool {
	return server != nil && (row.UserID == server.GetUserID() || OwnerIsAdminLookup != nil && OwnerIsAdminLookup(row.UserID))
}
