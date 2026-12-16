package handlers

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"github.com/xuri/excelize/v2"
)

type AttendanceReportData struct {
	Data []models.AttendanceReportRow
}

type ProgramOutcomesReportData struct {
	Data          []models.ProgramOutcomesReportRow
	Classes       []models.ProgramClassBreakdownRow
	IncludeStatus bool
}

func programStatusLabel(isActive bool) string {
	if isActive {
		return "Active"
	}
	return "Inactive"
}

type FacilityComparisonReportData struct {
	Data []models.FacilityComparisonReportRow
}

func (r AttendanceReportData) Len() int {
	return len(r.Data)
}

func (r AttendanceReportData) ToCSV() ([][]string, error) {
	csvData := [][]string{
		{"Date", "Program Name", "Class Name", "Facility", "Resident Name", "DOC ID", "Attendance Status", "Note"},
	}

	for _, row := range r.Data {
		csvData = append(csvData, []string{
			row.Date.Format("2006-01-02"),
			row.ProgramName,
			row.ClassName,
			row.FacilityName,
			formatResidentName(row.StudentLastName, row.StudentFirstName),
			row.DocID,
			row.AttendanceStatus.HumanReadable(),
			models.FormatNullableString(row.AbsenceReason),
		})
	}

	return csvData, nil
}

func (r ProgramOutcomesReportData) Len() int {
	return len(r.Data)
}

func (r ProgramOutcomesReportData) headers() []string {
	headers := []string{"Program Name", "Program Type", "Facilities Active", "Total Classes", "Currently Enrolled", "Enrolled in Range", "Total Capacity", "Utilization %"}
	// Status is appended (never inserted) so the fixed column positions the PDF
	// template maps stay stable; the extra trailing column is hidden in the PDF
	// unless requested.
	if r.IncludeStatus {
		headers = append(headers, "Status")
	}
	return headers
}

func (r ProgramOutcomesReportData) rowValues(row models.ProgramOutcomesReportRow) []string {
	values := []string{
		row.ProgramName,
		humanizeProgramTypes(row.ProgramType),
		strconv.Itoa(row.FacilitiesActive),
		strconv.Itoa(row.TotalClasses),
		strconv.Itoa(row.ActiveEnrollments),
		strconv.Itoa(row.TotalEnrollments),
		strconv.Itoa(row.TotalCapacity),
		strconv.Itoa(row.Utilization),
	}
	if r.IncludeStatus {
		values = append(values, programStatusLabel(row.IsActive))
	}
	return values
}

func (r ProgramOutcomesReportData) rowCells(row models.ProgramOutcomesReportRow) []any {
	cells := []any{
		row.ProgramName,
		humanizeProgramTypes(row.ProgramType),
		row.FacilitiesActive,
		row.TotalClasses,
		row.ActiveEnrollments,
		row.TotalEnrollments,
		row.TotalCapacity,
		row.Utilization,
	}
	if r.IncludeStatus {
		cells = append(cells, programStatusLabel(row.IsActive))
	}
	return cells
}

func (r ProgramOutcomesReportData) ToCSV() ([][]string, error) {
	csvData := [][]string{r.headers()}
	for _, row := range r.Data {
		csvData = append(csvData, r.rowValues(row))
	}

	return csvData, nil
}

func humanizeProgramTypes(agg string) string {
	if agg == "" || agg == "N/A" {
		return agg
	}
	parts := strings.Split(agg, ",")
	for i, p := range parts {
		parts[i] = HumanReadableProgType(strings.TrimSpace(p))
	}
	return strings.Join(parts, ", ")
}

func (r FacilityComparisonReportData) Len() int {
	return len(r.Data)
}

func (r FacilityComparisonReportData) ToCSV() ([][]string, error) {
	csvData := [][]string{
		{"Facility", "Total Programs", "Active Programs", "Total Enrollments", "Active Enrollments", "Completion Rate (%)", "Attendance Rate (%)", "Top Program Type", "Total Credit Hours", "Certificates Earned", "Last Activity Date"},
	}

	for _, row := range r.Data {
		lastActivity := ""
		if row.LastActivityDate != nil {
			lastActivity = row.LastActivityDate.Format("2006-01-02")
		}

		csvData = append(csvData, []string{
			row.FacilityName,
			strconv.Itoa(row.TotalPrograms),
			strconv.Itoa(row.ActivePrograms),
			strconv.Itoa(row.TotalEnrollments),
			strconv.Itoa(row.ActiveEnrollments),
			strconv.FormatFloat(row.CompletionRate, 'f', 2, 64),
			strconv.FormatFloat(row.AttendanceRate, 'f', 2, 64),
			HumanReadableProgType(row.TopProgramType),
			strconv.FormatFloat(row.TotalCreditHours, 'f', 2, 64),
			strconv.Itoa(row.CertificatesEarned),
			lastActivity,
		})
	}

	return csvData, nil
}

//nolint:errcheck // Excel cell setting errors are unlikely and checked at sheet creation
func (r AttendanceReportData) ToExcel() (*excelize.File, error) {
	f := excelize.NewFile()
	sheetName := "Attendance Report"
	index, err := f.NewSheet(sheetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel sheet: %w", err)
	}
	f.SetActiveSheet(index)

	headers := []string{"Date", "Program Name", "Class Name", "Facility", "Resident Name", "DOC ID", "Attendance Status", "Note"}
	for i, header := range headers {
		cell := fmt.Sprintf("%s1", excelColumnName(i))
		f.SetCellValue(sheetName, cell, header)
	}

	for i, row := range r.Data {
		rowNum := i + 2
		f.SetCellValue(sheetName, fmt.Sprintf("A%d", rowNum), row.Date.Format("2006-01-02"))
		f.SetCellValue(sheetName, fmt.Sprintf("B%d", rowNum), row.ProgramName)
		f.SetCellValue(sheetName, fmt.Sprintf("C%d", rowNum), row.ClassName)
		f.SetCellValue(sheetName, fmt.Sprintf("D%d", rowNum), row.FacilityName)
		f.SetCellValue(sheetName, fmt.Sprintf("E%d", rowNum), formatResidentName(row.StudentLastName, row.StudentFirstName))
		f.SetCellValue(sheetName, fmt.Sprintf("F%d", rowNum), row.DocID)
		f.SetCellValue(sheetName, fmt.Sprintf("G%d", rowNum), row.AttendanceStatus.HumanReadable())
		f.SetCellValue(sheetName, fmt.Sprintf("H%d", rowNum), models.FormatNullableString(row.AbsenceReason))
	}

	return f, nil
}

//nolint:errcheck // Excel cell setting errors are unlikely and checked at sheet creation
func (r ProgramOutcomesReportData) ToExcel() (*excelize.File, error) {
	f := excelize.NewFile()
	sheetName := "Program Outcomes"
	index, err := f.NewSheet(sheetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel sheet: %w", err)
	}
	f.SetActiveSheet(index)

	for i, header := range r.headers() {
		cell := fmt.Sprintf("%s1", excelColumnName(i))
		f.SetCellValue(sheetName, cell, header)
	}

	for i, row := range r.Data {
		rowNum := i + 2
		for j, val := range r.rowCells(row) {
			f.SetCellValue(sheetName, fmt.Sprintf("%s%d", excelColumnName(j), rowNum), val)
		}
	}

	if len(r.Classes) > 0 {
		titleRow := len(r.Data) + 3 // one blank spacer row after the program rows
		f.SetCellValue(sheetName, fmt.Sprintf("A%d", titleRow), "Class Breakdown")

		classHeaders := []string{"Class", "Status", "Credit Hours", "Capacity", "Currently Enrolled", "Enrolled in Range", "Utilization %"}
		headerRow := titleRow + 1
		for i, h := range classHeaders {
			f.SetCellValue(sheetName, fmt.Sprintf("%s%d", excelColumnName(i), headerRow), h)
		}

		for k, cr := range r.subRows() {
			rowNum := headerRow + 1 + k
			for j, val := range cr {
				f.SetCellValue(sheetName, fmt.Sprintf("%s%d", excelColumnName(j), rowNum), val)
			}
		}
	}

	return f, nil
}

//nolint:errcheck // Excel cell setting errors are unlikely and checked at sheet creation
func (r FacilityComparisonReportData) ToExcel() (*excelize.File, error) {
	f := excelize.NewFile()
	sheetName := "Facility Comparison"
	index, err := f.NewSheet(sheetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel sheet: %w", err)
	}
	f.SetActiveSheet(index)

	headers := []string{"Facility", "Total Programs", "Active Programs", "Total Enrollments", "Active Enrollments", "Completion Rate (%)", "Attendance Rate (%)", "Top Program Type", "Total Credit Hours", "Certificates Earned", "Last Activity Date"}
	for i, header := range headers {
		cell := fmt.Sprintf("%s1", excelColumnName(i))
		f.SetCellValue(sheetName, cell, header)
	}

	for i, row := range r.Data {
		rowNum := i + 2
		lastActivity := ""
		if row.LastActivityDate != nil {
			lastActivity = row.LastActivityDate.Format("2006-01-02")
		}

		f.SetCellValue(sheetName, fmt.Sprintf("A%d", rowNum), row.FacilityName)
		f.SetCellValue(sheetName, fmt.Sprintf("B%d", rowNum), row.TotalPrograms)
		f.SetCellValue(sheetName, fmt.Sprintf("C%d", rowNum), row.ActivePrograms)
		f.SetCellValue(sheetName, fmt.Sprintf("D%d", rowNum), row.TotalEnrollments)
		f.SetCellValue(sheetName, fmt.Sprintf("E%d", rowNum), row.ActiveEnrollments)
		f.SetCellValue(sheetName, fmt.Sprintf("F%d", rowNum), fmt.Sprintf("%.2f", row.CompletionRate))
		f.SetCellValue(sheetName, fmt.Sprintf("G%d", rowNum), fmt.Sprintf("%.2f", row.AttendanceRate))
		f.SetCellValue(sheetName, fmt.Sprintf("H%d", rowNum), HumanReadableProgType(row.TopProgramType))
		f.SetCellValue(sheetName, fmt.Sprintf("I%d", rowNum), fmt.Sprintf("%.2f", row.TotalCreditHours))
		f.SetCellValue(sheetName, fmt.Sprintf("J%d", rowNum), row.CertificatesEarned)
		f.SetCellValue(sheetName, fmt.Sprintf("K%d", rowNum), lastActivity)
	}

	return f, nil
}

func (r AttendanceReportData) ToPDF() (pdfReport, error) {
	tableData := make([][]string, len(r.Data))
	for i, row := range r.Data {
		tableData[i] = []string{
			row.Date.Format("2006-01-02"),
			row.ProgramName,
			row.ClassName,
			row.FacilityName,
			formatResidentName(row.StudentLastName, row.StudentFirstName),
			row.DocID,
			row.AttendanceStatus.HumanReadable(),
			models.FormatNullableString(row.AbsenceReason),
		}
	}

	return pdfReport{
		Title: "Attendance Records",
		Rows:  tableData,
	}, nil
}

func (r ProgramOutcomesReportData) ToPDF() (pdfReport, error) {
	tableData := make([][]string, len(r.Data))
	for i, row := range r.Data {
		tableData[i] = r.rowValues(row)
	}

	return pdfReport{
		Title:   "Program Export",
		Rows:    tableData,
		SubRows: r.subRows(),
		// Toggles the trailing Status column in the PDF template.
		Params: map[string]string{
			"ShowStatus": strconv.FormatBool(r.IncludeStatus),
		},
	}, nil
}

func (r ProgramOutcomesReportData) subRows() [][]string {
	rows := make([][]string, len(r.Classes))
	for i, c := range r.Classes {
		util := 0
		if c.Capacity > 0 {
			util = int(math.Round(100.0 * float64(c.ActiveEnrollments) / float64(c.Capacity)))
		}
		creditHours := ""
		if c.CreditHours != nil {
			creditHours = strconv.FormatInt(*c.CreditHours, 10)
		}
		rows[i] = []string{
			c.ClassName,
			c.Status,
			creditHours,
			strconv.Itoa(c.Capacity),
			strconv.Itoa(c.ActiveEnrollments),
			strconv.Itoa(c.RangeEnrollments),
			strconv.Itoa(util) + "%",
		}
	}
	return rows
}

func (r FacilityComparisonReportData) ToPDF() (pdfReport, error) {
	tableData := make([][]string, len(r.Data))
	for i, row := range r.Data {
		lastActivity := ""
		if row.LastActivityDate != nil {
			lastActivity = row.LastActivityDate.Format("2006-01-02")
		}
		tableData[i] = []string{
			row.FacilityName,
			fmt.Sprintf("%d", row.TotalPrograms),
			fmt.Sprintf("%d", row.ActivePrograms),
			fmt.Sprintf("%d", row.TotalEnrollments),
			fmt.Sprintf("%d", row.ActiveEnrollments),
			fmt.Sprintf("%.1f", row.CompletionRate),
			fmt.Sprintf("%.1f", row.AttendanceRate),
			HumanReadableProgType(row.TopProgramType),
			fmt.Sprintf("%.1f", row.TotalCreditHours),
			fmt.Sprintf("%d", row.CertificatesEarned),
			lastActivity,
		}
	}

	return pdfReport{
		Title: "Facility Comparison",
		Rows:  tableData,
	}, nil
}

func FormatNullableInt(val *int) string {
	if val == nil {
		return ""
	}
	return strconv.Itoa(*val)
}

func excelColumnName(col int) string {
	name := ""
	for col >= 0 {
		name = string(rune('A'+(col%26))) + name
		col = col/26 - 1
	}
	return name
}

func HumanReadableProgType(s string) string {
	return models.ProgType(s).HumanReadable()
}

func HumanReadableFundingType(s string) string {
	return models.FundingType(s).HumanReadable()
}

// ---- Class Roster report ----

type ClassRosterReportData struct {
	Data                    []models.ClassRosterReportRow
	IncludeIncompleteReason bool
	IncludeAttendanceRate   bool
	IncludeEnrollmentDates  bool
}

func (r ClassRosterReportData) Len() int {
	return len(r.Data)
}

func (r ClassRosterReportData) headers() []string {
	headers := []string{"Resident Name", "DOC ID", "Enrollment Status"}
	if r.IncludeIncompleteReason {
		headers = append(headers, "Incomplete Reason")
	}
	if r.IncludeAttendanceRate {
		headers = append(headers, "Avg Attendance Rate")
	}
	if r.IncludeEnrollmentDates {
		headers = append(headers, "Enrolled At", "Ended At")
	}
	return headers
}

func (r ClassRosterReportData) rowValues(row models.ClassRosterReportRow) []string {
	status, reason := splitEnrollmentStatus(row.EnrollmentStatus)
	values := []string{
		formatResidentName(row.NameLast, row.NameFirst),
		row.DocID,
		status,
	}
	if r.IncludeIncompleteReason {
		values = append(values, reason)
	}
	if r.IncludeAttendanceRate {
		values = append(values, formatAttendanceRate(row.SessionsAttended, row.TotalSessions))
	}
	if r.IncludeEnrollmentDates {
		values = append(values, formatReportDate(row.EnrolledAt), formatReportDate(row.EndedAt))
	}
	return values
}

func (r ClassRosterReportData) ToCSV() ([][]string, error) {
	csvData := [][]string{r.headers()}
	for _, row := range r.Data {
		csvData = append(csvData, r.rowValues(row))
	}
	return csvData, nil
}

//nolint:errcheck // Excel cell setting errors are unlikely and checked at sheet creation
func (r ClassRosterReportData) ToExcel() (*excelize.File, error) {
	f := excelize.NewFile()
	sheetName := "Class Roster"
	index, err := f.NewSheet(sheetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel sheet: %w", err)
	}
	f.SetActiveSheet(index)

	for i, header := range r.headers() {
		f.SetCellValue(sheetName, fmt.Sprintf("%s1", excelColumnName(i)), header)
	}
	for i, row := range r.Data {
		for j, val := range r.rowValues(row) {
			f.SetCellValue(sheetName, fmt.Sprintf("%s%d", excelColumnName(j), i+2), val)
		}
	}

	return f, nil
}

func (r ClassRosterReportData) ToPDF() (pdfReport, error) {
	tableData := make([][]string, len(r.Data))
	for i, row := range r.Data {
		status, reason := splitEnrollmentStatus(row.EnrollmentStatus)
		tableData[i] = []string{
			formatResidentName(row.NameLast, row.NameFirst),
			row.DocID,
			status,
			reason,
			formatAttendanceRate(row.SessionsAttended, row.TotalSessions),
			formatReportDate(row.EnrolledAt),
			formatReportDate(row.EndedAt),
		}
	}

	return pdfReport{
		Title: "Class Roster",
		Rows:  tableData,
		// use these to hide/show columns in report
		Params: map[string]string{
			"ShowIncompleteReason": strconv.FormatBool(r.IncludeIncompleteReason),
			"ShowAttendanceRate":   strconv.FormatBool(r.IncludeAttendanceRate),
			"ShowEnrollmentDates":  strconv.FormatBool(r.IncludeEnrollmentDates),
		},
	}, nil
}

// ---- Resident Profile report ----

type ResidentProfileReportData struct {
	Data []models.ResidentProfileReportRow
}

var residentProfileHeaders = []string{
	"Resident Name", "DOC ID", "Facility", "Program Name", "Class Name",
	"Enrollment Status", "Enrolled Date", "End Date", "Sessions Attended",
	"Total Sessions", "Attendance Rate", "Completion Status",
}

func (r ResidentProfileReportData) Len() int {
	return len(r.Data)
}

func (r ResidentProfileReportData) rowValues(row models.ResidentProfileReportRow) []string {
	return []string{
		formatResidentName(row.NameLast, row.NameFirst),
		row.DocID,
		row.FacilityName,
		row.ProgramName,
		row.ClassName,
		enrollmentStatusDisplay(row.EnrollmentStatus),
		formatReportDate(row.EnrolledAt),
		formatReportDate(row.EndedAt),
		strconv.Itoa(row.SessionsAttended),
		strconv.Itoa(row.TotalSessions),
		formatAttendanceRate(row.SessionsAttended, row.TotalSessions),
		enrollmentCompletionStatus(row.EnrollmentStatus),
	}
}

func (r ResidentProfileReportData) ToCSV() ([][]string, error) {
	csvData := [][]string{residentProfileHeaders}
	for _, row := range r.Data {
		csvData = append(csvData, r.rowValues(row))
	}
	return csvData, nil
}

//nolint:errcheck // Excel cell setting errors are unlikely and checked at sheet creation
func (r ResidentProfileReportData) ToExcel() (*excelize.File, error) {
	f := excelize.NewFile()
	sheetName := "Resident Profile"
	index, err := f.NewSheet(sheetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel sheet: %w", err)
	}
	f.SetActiveSheet(index)

	for i, header := range residentProfileHeaders {
		f.SetCellValue(sheetName, fmt.Sprintf("%s1", excelColumnName(i)), header)
	}
	for i, row := range r.Data {
		for j, val := range r.rowValues(row) {
			f.SetCellValue(sheetName, fmt.Sprintf("%s%d", excelColumnName(j), i+2), val)
		}
	}

	return f, nil
}

func (r ResidentProfileReportData) ToPDF() (pdfReport, error) {
	tableData := make([][]string, len(r.Data))
	for i, row := range r.Data {
		tableData[i] = r.rowValues(row)
	}

	return pdfReport{
		Title: "Resident Profile",
		Rows:  tableData,
	}, nil
}

// ---- shared enrollment/report helpers ----
func formatResidentName(last, first string) string {
	name := strings.TrimSpace(fmt.Sprintf("%s, %s", last, first))
	return strings.Trim(name, ", ")
}

func formatReportDate(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}

func formatAttendanceRate(attended, total int) string {
	if total <= 0 {
		return "0.0%"
	}
	return fmt.Sprintf("%.1f%%", 100.0*float64(attended)/float64(total))
}

func splitEnrollmentStatus(status string) (display string, reason string) {
	if reason, ok := strings.CutPrefix(status, "Incomplete:"); ok {
		return "Incomplete", strings.TrimSpace(reason)
	}
	return status, ""
}

func enrollmentStatusDisplay(status string) string {
	if _, reason := splitEnrollmentStatus(status); reason != "" {
		return reason
	}
	return status
}

func enrollmentCompletionStatus(status string) string {
	switch {
	case status == string(models.EnrollmentCompleted):
		return "Completed"
	case status == string(models.Enrolled):
		return "In Progress"
	case status == string(models.EnrollmentCancelled):
		return "Cancelled"
	case strings.HasPrefix(status, "Incomplete:"):
		return "Incomplete"
	default:
		return status
	}
}

// ---- Program Costs report ----

// costCellKind is what a Program Costs cell holds, which says how Excel
// formats its number.
type costCellKind int

const (
	costText costCellKind = iota
	costMoney
	costPercent
	costCount
)

// costCell is one cell of the Program Costs export: the text the CSV and PDF
// show, and the value Excel stores, nil for a blank cell. Excel stores money
// in dollars and a percent as a fraction, and formats them to read like the
// text.
type costCell struct {
	kind  costCellKind
	text  string
	value any
}

func textCell(s string) costCell {
	if s == "" {
		return costCell{kind: costText}
	}
	return costCell{kind: costText, text: s, value: s}
}

// moneyCell is cents as whole dollars, blank when nil.
func moneyCell(cents *int64) costCell {
	if cents == nil {
		return costCell{kind: costMoney}
	}
	return costCell{kind: costMoney, text: formatWholeUSD(*cents), value: float64(*cents) / 100}
}

// percentCell is a percentage, whole, blank when nil. Excel gets the whole
// percentage too: rounding the exact one itself, it could round a half the
// other way.
func percentCell(percent *float64) costCell {
	if percent == nil {
		return costCell{kind: costPercent}
	}
	whole := math.Round(*percent)
	return costCell{kind: costPercent, text: strconv.Itoa(int(whole)) + "%", value: whole / 100}
}

func countCell(n int) costCell {
	return costCell{kind: costCount, text: strconv.Itoa(n), value: n}
}

// programCostColumn is a column of the Program Costs export. key is how a
// request names it.
type programCostColumn struct {
	key    string
	header string
}

// programCostColumns are every column of the Program Costs export, in order.
var programCostColumns = []programCostColumn{
	{"program_name", "Program Name"},
	{"program_type", "Program Type"},
	{"funding_type", "Funding Type"},
	{"facility", "Facility"},
	{"pricing_method", "Pricing Method"},
	{"period_start", "Period Start"},
	{"period_end", "Period End"},
	{"total_cost", "Total Cost"},
	{"cost_to_date", "Cost to Date"},
	{"avg_utilization", "Avg Utilization (Period)"},
	{"unused_spend", "Unused Spend"},
	{"participants_served", "Participants Served"},
	{"completions", "Completions"},
	{"cost_per_participant", "Cost per Participant Served"},
	{"cost_per_completion", "Cost per Completion"},
	{"as_of", "As Of"},
}

// programCostCell is row's cell in the column key, as of asOf.
func programCostCell(key string, row models.ProgramCostReportRow, asOf time.Time) costCell {
	f := row.Figures
	switch key {
	case "program_name":
		return textCell(row.Program.Name)
	case "program_type":
		return textCell(programTypeNames(row.Program.ProgramTypes))
	case "funding_type":
		return textCell(row.Program.FundingType.HumanReadable())
	case "facility":
		return textCell(costRowFacility(row))
	case "pricing_method":
		return textCell(pricingMethodLabel(row.PricingMethod))
	case "period_start":
		return textCell(row.StartDate.Format(models.CostDateFormat))
	case "period_end":
		return textCell(row.EndDate.Format(models.CostDateFormat))
	case "total_cost":
		return moneyCell(&f.TotalCents)
	case "cost_to_date":
		return moneyCell(&f.CostToDateCents)
	case "avg_utilization":
		return percentCell(f.AverageUtilization)
	case "unused_spend":
		return moneyCell(f.UnusedSpendCents)
	case "participants_served":
		return countCell(f.Participants)
	case "completions":
		return countCell(f.Completions)
	case "cost_per_participant":
		return moneyCell(f.CostPerParticipantCents)
	case "cost_per_completion":
		return moneyCell(f.CostPerCompletionCents)
	case "as_of":
		return textCell(asOf.Format(models.CostDateFormat))
	default:
		return textCell("")
	}
}

// programCostColumnsFor is the columns keys names, in the export's order, or
// every column when keys is empty. An unknown key is an error.
func programCostColumnsFor(keys []string) ([]programCostColumn, error) {
	if len(keys) == 0 {
		return programCostColumns, nil
	}
	for _, k := range keys {
		if !slices.ContainsFunc(programCostColumns, func(c programCostColumn) bool { return c.key == k }) {
			return nil, fmt.Errorf("unknown column %q", k)
		}
	}
	var columns []programCostColumn
	for _, c := range programCostColumns {
		if slices.Contains(keys, c.key) {
			columns = append(columns, c)
		}
	}
	return columns, nil
}

// programCostGapHeaders are the columns of the programs without a cost record.
var programCostGapHeaders = []string{"Program Name", "Program Type", "Funding Type", "Facility", "Note"}

// programCostNotes explain the Program Costs export's figures to a reader
// without the app.
var programCostNotes = []string{
	"One row per cost record. A statewide record has a row for each facility it covers, with that facility's share of the cost, " +
		"split by the seat-days used there; its utilization is the whole record's. Until a seat is used it can't be split, so it has one Statewide row.",
	"Cost to Date is the total cost prorated to the As Of date, or the whole cost once the period has ended. " +
		"Unused Spend is the part of the cost to date that paid for seats no one used.",
	"Avg Utilization (Period) and Unused Spend are blank when they can't be measured: no class has run in the period, " +
		"a class has no capacity, or the period hasn't started. Cost per Participant Served and Cost per Completion divide " +
		"the total cost, and are blank with no participants or completions.",
}

// ProgramCostsReportData is the Program Costs export with the columns asked
// for.
type ProgramCostsReportData struct {
	Report  models.ProgramCostReport
	Columns []programCostColumn
}

func (r ProgramCostsReportData) Len() int {
	return len(r.Report.Rows)
}

func (r ProgramCostsReportData) headers() []string {
	headers := make([]string, 0, len(r.Columns))
	for _, c := range r.Columns {
		headers = append(headers, c.header)
	}
	return headers
}

func (r ProgramCostsReportData) cells(row models.ProgramCostReportRow) []costCell {
	cells := make([]costCell, 0, len(r.Columns))
	for _, c := range r.Columns {
		cells = append(cells, programCostCell(c.key, row, r.Report.AsOf))
	}
	return cells
}

func (r ProgramCostsReportData) gapRows() [][]string {
	rows := make([][]string, 0, len(r.Report.WithoutCost))
	for _, g := range r.Report.WithoutCost {
		rows = append(rows, []string{
			g.Program.Name,
			programTypeNames(g.Program.ProgramTypes),
			g.Program.FundingType.HumanReadable(),
			g.FacilityName,
			"No cost record",
		})
	}
	return rows
}

// ToCSV is the records, then the programs without a cost record when there
// are any, then the notes, each after a blank line.
func (r ProgramCostsReportData) ToCSV() ([][]string, error) {
	csvData := [][]string{r.headers()}
	for _, row := range r.Report.Rows {
		values := []string{}
		for _, c := range r.cells(row) {
			values = append(values, c.text)
		}
		csvData = append(csvData, values)
	}
	if gaps := r.gapRows(); len(gaps) > 0 {
		csvData = append(csvData, []string{}, []string{"Programs without a cost record"}, programCostGapHeaders)
		csvData = append(csvData, gaps...)
	}
	csvData = append(csvData, []string{}, []string{"Notes"})
	for _, note := range programCostNotes {
		csvData = append(csvData, []string{note})
	}
	return csvData, nil
}

//nolint:errcheck // Excel cell setting errors are unlikely and checked at sheet creation
func (r ProgramCostsReportData) ToExcel() (*excelize.File, error) {
	f := excelize.NewFile()
	sheetName := "Program Costs"
	index, err := f.NewSheet(sheetName)
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel sheet: %w", err)
	}
	f.SetActiveSheet(index)
	moneyFormat := "$#,##0"
	money, err := f.NewStyle(&excelize.Style{CustomNumFmt: &moneyFormat})
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel money style: %w", err)
	}
	// Built-in format 9 is 0%.
	percent, err := f.NewStyle(&excelize.Style{NumFmt: 9})
	if err != nil {
		return nil, fmt.Errorf("failed to create Excel percent style: %w", err)
	}

	for i, header := range r.headers() {
		f.SetCellValue(sheetName, fmt.Sprintf("%s1", excelColumnName(i)), header)
	}
	for i, row := range r.Report.Rows {
		for j, c := range r.cells(row) {
			if c.value == nil {
				continue
			}
			cell := fmt.Sprintf("%s%d", excelColumnName(j), i+2)
			f.SetCellValue(sheetName, cell, c.value)
			switch c.kind {
			case costMoney:
				f.SetCellStyle(sheetName, cell, cell, money)
			case costPercent:
				f.SetCellStyle(sheetName, cell, cell, percent)
			}
		}
	}

	next := len(r.Report.Rows) + 3 // one blank spacer row after the records
	if gaps := r.gapRows(); len(gaps) > 0 {
		f.SetCellValue(sheetName, fmt.Sprintf("A%d", next), "Programs without a cost record")
		for i, header := range programCostGapHeaders {
			f.SetCellValue(sheetName, fmt.Sprintf("%s%d", excelColumnName(i), next+1), header)
		}
		for k, gap := range gaps {
			for j, val := range gap {
				f.SetCellValue(sheetName, fmt.Sprintf("%s%d", excelColumnName(j), next+2+k), val)
			}
		}
		next += len(gaps) + 3
	}
	f.SetCellValue(sheetName, fmt.Sprintf("A%d", next), "Notes")
	for k, note := range programCostNotes {
		f.SetCellValue(sheetName, fmt.Sprintf("A%d", next+1+k), note)
	}

	return f, nil
}

// ToPDF hands the template every column of each record, and which ones to
// show, as "|key|key|", so its fixed columns stay in place.
func (r ProgramCostsReportData) ToPDF() (pdfReport, error) {
	all := ProgramCostsReportData{Report: r.Report, Columns: programCostColumns}
	tableData := make([][]string, len(r.Report.Rows))
	for i, row := range r.Report.Rows {
		for _, c := range all.cells(row) {
			tableData[i] = append(tableData[i], c.text)
		}
	}
	shown := "|"
	for _, c := range r.Columns {
		shown += c.key + "|"
	}

	return pdfReport{
		Title:   "Program Costs",
		Rows:    tableData,
		SubRows: r.gapRows(),
		Params: map[string]string{
			"Columns": shown,
			"Notes":   strings.Join(programCostNotes, "\n\n"),
		},
	}, nil
}

// costRowFacility is a Program Costs row's facility, saying when it's a
// share of a statewide record or a whole one.
func costRowFacility(row models.ProgramCostReportRow) string {
	switch row.Scope {
	case models.CostReportShare:
		return row.FacilityName + " (statewide share)"
	case models.CostReportUnsplit:
		if row.Ended {
			return "Statewide (no seat was used)"
		}
		return "Statewide (not split yet)"
	default:
		return row.FacilityName
	}
}

func pricingMethodLabel(method models.PricingMethod) string {
	if method == models.PricingPerSeat {
		return "Per seat"
	}
	return "Bulk"
}

func programTypeNames(types []models.ProgType) string {
	names := make([]string, 0, len(types))
	for _, t := range types {
		names = append(names, t.HumanReadable())
	}
	return strings.Join(names, ", ")
}

// formatWholeUSD is cents, never negative, as whole dollars, such as
// $18,000.
func formatWholeUSD(cents int64) string {
	s := strconv.FormatInt((cents+50)/100, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return "$" + s
}
