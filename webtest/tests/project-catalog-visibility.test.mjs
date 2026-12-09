import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from '../lib/load-app.mjs';

test('project catalog can hide templates and unused template roles without breaking saved references', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  app.evaluate(`
    state.projectFilter='p';
    state.data.projects=[{id:'p',workflowId:'old',hideTemplateCatalogItems:true},{id:'q'}];
    state.data.workflows=[
      {id:'template',generic:true,nodes:[{agentId:'legacy'}]},
      {id:'old',projectId:'p',tags:['generic-source:template'],nodes:[{agentId:'legacy'},{agentId:'mr'}]},
      {id:'new',projectId:'p',shared:true,nodes:[{agentId:'mr'},{agentId:'review'}]}];
    state.data.agents=[
      {id:'legacy',projectId:'p',name:'独立评审'},
      {id:'review',projectId:'p',name:'独立评审'},
      {id:'mr',projectId:'p',name:'发起 MR'},
      {id:'baseline-align-resolver',shared:true}];
    state.workflow=state.data.workflows[1];state.agentScope='project';state.sopScope='project';
  `);
  const ids = expr => Array.from(app.evaluate(expr), x=>x.id);
  assert.deepEqual(ids('scopedWorkflows()'),['new']);
  assert.deepEqual(ids('scopedAgents()'),['review','mr']);
  assert.equal(app.evaluate("openableWorkflow('old').id"),'old');
  assert.equal(app.evaluate("workflowAgent('legacy').id"),'legacy');
  app.evaluate('renderSOPCatalog();renderAgents()');
  assert.equal(app.document.querySelector('[data-scope-count="sop-project"]').textContent,'1');
  assert.equal(app.document.querySelector('[data-scope-count="agent-project"]').textContent,'2');
  assert.equal(app.document.querySelector('#sopProjectDefault').hidden,true);
  assert.equal(app.document.querySelector('[data-scope-for="sop"] [data-scope="generic"]').hidden,true);
  app.evaluate("state.agentScope='shared'");
  assert.deepEqual(ids('scopedAgents()'),[]);
  app.evaluate("state.sopScope='generic';state.projectFilter='q';renderCatalogScopes()");
  assert.deepEqual(ids('scopedWorkflows()'),['template']);
  assert.deepEqual(ids('scopedAgents()'),['baseline-align-resolver']);
  assert.equal(app.document.querySelector('[data-scope-for="sop"] [data-scope="generic"]').hidden,false);
  app.evaluate("state.projectFilter='p';state.data.projects[0].hideTemplateCatalogItems=false;state.sopScope='project';state.agentScope='project'");
  assert.deepEqual(ids('scopedWorkflows()'),['old','new']);
  assert.equal(ids('scopedAgents()').includes('legacy'),true);
});

test('the default LOOP menu follows the edited project and preserves a hidden binding on save', async t => {
  const app = await loadApp();
  t.after(app.close);
  app.router.put('/api/projects', call => call.body);
  app.evaluate(`
    Object.assign(state.data.projects[0],{ownerId:1,key:'ATL',workflowId:'old',hideTemplateCatalogItems:true});
    state.data.workflows=[
      {id:'old',name:'Old default',projectId:'project-1',tags:['generic-source:builtin']},
      {id:'builtin',name:'Built-in template',generic:true},
      {id:'new',name:'Shared flow',projectId:'other',shared:true},
      {id:'private',name:'Private flow',projectId:'other'}];
    state.currentUser.isPlatformAdmin=true;state.projectFilter='other';
    state.projectAdminDetailId='project-1';renderProjectDetail({force:true});
  `);
  const form=app.document.querySelector('#projectAdminForm');
  const select=form.elements.workflowId;
  const choices=()=>Array.from(select.options).filter(o=>o.value&&!o.hidden).map(o=>o.value);
  assert.deepEqual(choices(),['new']);
  assert.equal(select.value,'old');
  const checkbox=form.elements.hideTemplateCatalogItems;
  checkbox.click();
  assert.deepEqual(choices(),['old','builtin','new']);
  checkbox.click();
  assert.deepEqual(choices(),['new']);
  await app.evaluate("saveProjectAdmin({preventDefault(){},currentTarget:document.querySelector('#projectAdminForm')})");
  assert.equal(app.router.calls.filter(c=>c.method==='PUT'&&c.path==='/api/projects').at(-1)?.body.workflowId,'old');
});
