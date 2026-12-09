package repo

import (
	"agentflow/internal/domain"
	"testing"
)

func TestProjectTemplateVisibilitySurvivesPartialSave(t *testing.T) {
	store, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	p := domain.Project{ID: "visibility", Name: "Example", WorkflowID: "original"}
	hidden := true
	p.HideTemplateCatalogItems = &hidden
	if err := store.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	p.HideTemplateCatalogItems = nil
	p.Name = "Renamed"
	if err := store.PutProject(p); err != nil {
		t.Fatal(err)
	}
	stored, ok := store.Project(p.ID)
	if !ok || stored.HideTemplateCatalogItems == nil || !*stored.HideTemplateCatalogItems || stored.WorkflowID != "original" {
		t.Fatal("unrelated save lost the catalog preference or default workflow")
	}
	hidden = false
	p.HideTemplateCatalogItems = &hidden
	if err := store.PutProject(p); err != nil {
		t.Fatal(err)
	}
	stored, _ = store.Project(p.ID)
	if stored.HideTemplateCatalogItems == nil || *stored.HideTemplateCatalogItems {
		t.Fatal("explicit false did not restore template visibility")
	}
}
