package router

import (
	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/services"
)

func configureStaffAPI(esc *escalated.Escalated, h *handlers.APIHandler, macros *services.MacroService, canned *services.CannedResponseService) {
	c := esc.Config
	h.RoutePrefix = c.RoutePrefix
	h.StaffAPI = handlers.StaffAPI{
		Users:     handlers.UserLookup{Name: c.UserName, Email: c.UserEmail},
		Directory: c.SkillAgentDirectory, Macros: macros, Canned: canned,
		DB: c.DB, Prefix: c.TablePrefix, IsAdmin: c.AdminCheck,
		Permissions: c.StaffPermissions,
	}
	if esc.Features.RolesPermissions {
		h.Permissions = esc.Roles().PermissionsOf
	}
}

func mountStaffAPI(r ticketRoutes, h *handlers.APIHandler) {
	r.Get("/agents", h.StaffAgents)
	r.Get("/canned-responses", h.StaffCanned)
	r.Get("/macros", h.StaffMacros)
	r.Patch("/tickets/{id}/status", h.StaffStatus)
	r.Patch("/tickets/{id}/priority", h.StaffPriority)
	r.Post("/tickets/{id}/assign", h.StaffAssign)
	r.Post("/tickets/{id}/reply", h.StaffReply)
	r.Post("/tickets/{id}/macro", h.StaffMacro)
	r.Delete("/tickets/{id}", h.StaffDelete)
}
