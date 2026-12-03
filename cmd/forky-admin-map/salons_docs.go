package main

// Coordination id: wa_bot_salons_crud_v1
//
// Salons (dining rooms) CRUD, including the DATE-SCOPED rows (a salon created
// for one specific date, e.g. an extra room for an event) and the per-date
// active override. The endpoints already exist and are in the op map; without
// the request contract admin_describe answered nothing and the models guessed
// camelCase bodies with fields the handler does not accept
// (displayOrder/floorName/floorNumber). readJSONBody uses
// DisallowUnknownFields, so the guess was rejected with 400 "Invalid JSON"
// (WhatsApp bot, production, 2026-12-03). Each entry is the exact contract of
// boConfigSalonWriteRequest / boConfigSalonDayStatusRequest.

const salonWriteFields = `{floorId:int (obligatorio; id de la planta, sale de admin_get_config_floors), name:string (obligatorio, ≤120), ` +
	`hasCapacityLimit:boolean (si true el aforo del salón cuenta contra el aforo de la planta), capacityLimit:int personas (0-2000; sin límite usa el valor por defecto 45), ` +
	`isActive:boolean (por defecto true), date?:"YYYY-MM-DD"}`

var salonsBodiesEs = map[string]string{
	"GET /config/salons":              `Sin body. query: date=YYYY-MM-DD opcional (con date devuelve cada salón con su estado EFECTIVO ese día: el override del día si existe, si no el global). Cada salón trae id, floorId, floorNumber, floorName, name, hasCapacityLimit, capacityLimit, isActive, displayOrder y dateScoped (la fecha a la que pertenece, vacío = salón global).`,
	"POST /config/salons":             `Crea un salón. ` + salonWriteFields + `. date: si viene, el salón existe SOLO para esa fecha (date-scoped; úsalo para montar un salón extra un día concreto); sin date es un salón global. El aforo del salón no puede pasar del aforo restante de la planta ese día. Devuelve {success, salon, salons}.`,
	"PUT /config/salons/{salonId}":    `Edita el salón salonId (mismos campos que POST). ` + salonWriteFields + `. OJO: date aquí solo se usa para validar aforo y devolver la lista de esa fecha; NO cambia la fecha a la que pertenece el salón. Devuelve {success, salon, salons}.`,
	"DELETE /config/salons/{salonId}": `Sin body. Elimina el salón salonId (y sus overrides por fecha). Devuelve {success}.`,
	"POST /config/salons/day-status":  `Abre o cierra UN salón en UNA fecha: {date:"YYYY-MM-DD" (obligatorio), salonId:int (obligatorio, de admin_get_config_salons), active:boolean (obligatorio)}. Si active coincide con el estado global del salón borra el override del día; si no, lo guarda. Devuelve {success, date, salons} con el estado efectivo de esa fecha.`,
}

func init() {
	for k, v := range salonsBodiesEs {
		bodiesEs[k] = v
	}
}
