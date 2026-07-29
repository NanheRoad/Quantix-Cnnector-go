package api

import (
	"net/http"

	"quantix-connector-go/internal/config"

	"github.com/gin-gonic/gin"
)

const connectorContractVersion = "1.1"

type workstationConfigRequest struct {
	WorkstationCode string `json:"workstation_code"`
	WorkstationName string `json:"workstation_name"`
}

func (s *Server) registerWorkstationRoutes(rg *gin.RouterGroup) {
	r := rg.Group("/api/workstation")
	r.GET("", s.getWorkstation)
	r.PUT("", s.updateWorkstation)
}

func (s *Server) getWorkstation(c *gin.Context) {
	c.JSON(http.StatusOK, s.workstationResponse())
}

func (s *Server) updateWorkstation(c *gin.Context) {
	var req workstationConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}
	code := config.NormalizeWorkstationCode(req.WorkstationCode)
	name := config.NormalizeWorkstationName(req.WorkstationName)
	if err := config.ValidateWorkstationCode(code); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}
	if err := config.SaveWorkstationSettings(code, name); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}

	// Reload effective values so WORKSTATION_* continues to take precedence over local storage.
	effective := config.Load()
	s.SetWorkstation(effective.WorkstationCode, effective.WorkstationName)
	c.JSON(http.StatusOK, s.workstationResponse())
}

func (s *Server) workstationResponse() gin.H {
	return gin.H{
		"connector_contract_version": connectorContractVersion,
		"workstation_code":           s.CurrentWorkstationCode(),
		"workstation_name":           s.CurrentWorkstationName(),
	}
}
