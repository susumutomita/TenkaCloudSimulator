package aws

// templateXML answers GetTemplate with the text that CreateStack received.
// The compiler refuses transforms, so both stages are always the same text.
func (s *StackStore) templateXML(region, name, stage string, authorize func(string) error) (string, error) {
	if name == "" {
		return "", ssmFailure{"ValidationError", "Specify a stack name or ID."}
	}
	if stage != "" && stage != "Original" && stage != "Processed" {
		return "", ssmFailure{"ValidationError", "TemplateStage must be Original or Processed."}
	}
	records, err := s.Records(region, name)
	if err != nil {
		return "", err
	}
	record := records[0]
	if err := authorize(record.ID); err != nil {
		return "", err
	}
	if record.Template == "" {
		return "", ssmFailure{"ValidationError", "The version that created this stack did not save its template."}
	}
	return "<TemplateBody>" + xmlText(record.Template) + "</TemplateBody>" +
		"<StagesAvailable><member>Original</member><member>Processed</member></StagesAvailable>", nil
}
