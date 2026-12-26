// Package mcpcontacts holds the MCP server's contact tools: search_contacts
// and get_contact read contacts, and create_contact, update_contact,
// add_contact_method and update_contact_method write them through the contact
// services' caller-transaction variants, in the call's transaction.
package mcpcontacts

import (
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/service"
)

// ErrContactNotFound answers a call naming a contact that does not exist,
// was deleted, or was merged into another (spec "Contact references"). Every
// tool that takes a contact_id answers it with this one refusal.
var ErrContactNotFound = &mcp.ToolError{
	Code:    "contact_not_found",
	Message: "No contact has that contact_id: it may have been deleted or merged into another contact. Find the contact with search_contacts and use the id it returns.",
}

// ContactToolDeps are the services the contact tools call.
type ContactToolDeps struct {
	Contacts   *service.ContactService
	Methods    *service.ContactMethodService
	Households *service.HouseholdService
}

// ContactTools is the contact tools' registration group (arc section 4). It
// panics when a dependency is nil.
func ContactTools(deps ContactToolDeps) []mcp.Tool {
	if deps.Contacts == nil || deps.Methods == nil || deps.Households == nil {
		panic("mcpcontacts: ContactTools needs the contact, contact method and household services")
	}
	return []mcp.Tool{
		mcp.Read("search_contacts",
			"Find contacts whose name or contact method value (email, phone, handle) matches query or contains it, best match first. When no contact matches, returns contacts whose name has a word near each word of query: one typo away for a word of 3 to 5 letters, two for 6 or more. Returns each contact's id, name, primary method, location and last contact time. Pass an id to get_contact for the full profile.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), searchContacts(deps.Contacts)),
		mcp.Read("get_contact",
			"Read one contact's profile (contact_id) or up to 25 profiles in one call (contact_ids): name, every contact method, cadence, contact-by date, last contact time, location, birthday, how met, and household with mailing address. Unset profile fields return as null. With contact_ids, returns {contacts, not_found}. Notes, facts, interactions and holiday cards have their own tools.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), getContact(deps.Contacts, deps.Households)),
		mcp.Read("list_contacts",
			"List live contacts with optional filters (cadence_filter, followup_filter, due) and sorting (name, location, birthday, last_contacted, last_response_at, contact_by, cadence). Use due=overdue, due_soon, or due (with optional within_days, default 7) to plan outreach; when due is set and sort is omitted, sorts by contact_by asc. For sort=cadence, asc puts no-cadence first and weekly last; use desc for most frequent first.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listContacts(deps.Contacts)),
		mcp.Read("list_birthdays",
			"List live contacts with upcoming birthdays within within_days from today (default 30, max 365), ordered by days_until, full_name, and id. Handles year wraparound; Feb 29 birthdays are observed on Feb 28 in non-leap years. When the birth year is unknown (sentinel year 1900), birth_year_known is false and birthday omits the year (MM-DD).",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listBirthdays(deps.Contacts)),
		mcp.Write("create_contact",
			"Create a new contact with a name and, optionally, contact methods. Method types: "+methodTypes+". To add a method to a contact that exists, use add_contact_method.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), false, createContact(deps.Contacts)),
		mcp.Write("update_contact",
			"Change a contact's full_name, cadence, or both. Fields you leave out keep their values; nothing can be cleared. To change a contact method, use update_contact_method.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, updateContact(deps.Contacts)),
		mcp.Write("skip_cycle",
			"Skip a contact's current cadence cycle, advancing contact_by and closing any pending follow-up reminder. Refuses contacts without a cadence.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, skipCycle(deps.Contacts)),
		mcp.Write("undo_skip",
			"Undo a contact's last skip while today is before the skipped-to date, restoring the previous contact_by. Does not reopen a follow-up reminder.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, undoSkip(deps.Contacts)),
		mcp.Write("add_contact_method",
			"Add a contact method to a contact. Method types: "+methodTypes+". The method is never made primary; use update_contact_method for that. If the contact already holds the value, returns that method and changes nothing.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), false, addContactMethod(deps.Methods)),
		mcp.Write("update_contact_method",
			"Change one of a contact's methods: its value, keeping its type, or make it the primary method, or both. Methods cannot be removed. To add a method, use add_contact_method.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, updateContactMethod(deps.Methods)),
	}
}
