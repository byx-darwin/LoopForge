import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from '../lib/load-app.mjs';

test('delivery gate is optional and applies only to the edited execution node', async t => {
  const app=await loadApp(); t.after(app.close);
  app.evaluate(`switchView('flow');state.workflow={id:'ci-flow',projectId:'project-1',name:'Delivery',status:'draft',nodes:[
    {id:'mr',name:'MR',type:'script',script:'true',position:{x:20,y:30}},
    {id:'next',name:'Next',type:'approval',position:{x:200,y:30}}
  ],edges:[{id:'edge',source:'mr',target:'next'}]};state.selectedNode='mr';renderProperties()`);
  const field=app.document.querySelector('[data-p="deliveryGate"]');
  assert.ok(field); assert.equal(field.value,'');
  field.value='mr-ci';field.dispatchEvent(new app.window.Event('input'));
  assert.equal(app.evaluate('state.workflow.nodes[0].deliveryGate'),'mr-ci');
  app.evaluate("state.selectedNode='next';renderProperties()");
  assert.equal(app.document.querySelector('[data-p="deliveryGate"]'),null);
});

test('run evidence shows source, check links and rechecks only a waiting node', async t=>{
  const app=await loadApp();t.after(app.close);
  const r={id:'run-ci',status:'running',nodes:{mr:{status:'waiting_ci',mrCI:{repositories:[
    {repository:'web',headSha:'1234567890abcdef',sourceBranch:'work',targetBranch:'main',state:'failed',
     url:'https://github.com/example/web/pull/2',writeback:'written',
     evidence:{baseSHA:'abcdef0123456789',checks:[{name:'Build',state:'failed',url:'https://github.com/example/web/actions/runs/1',detail:'Unit tests'}]}}
  ]}}}};
  const panel=app.document.createElement('div');
  panel.innerHTML=app.evaluate(`mrCIPanelHTML(${JSON.stringify(r)},'mr')`);
  assert.match(panel.textContent,/12345678/);assert.match(panel.textContent,/abcdef01/);
  assert.ok(panel.querySelector('a[href$="/actions/runs/1"]'));assert.ok(panel.querySelector('[data-recheck-ci]'));
  r.nodes.mr.status='succeeded';
  panel.innerHTML=app.evaluate(`mrCIPanelHTML(${JSON.stringify(r)},'mr')`);
  assert.equal(panel.querySelector('[data-recheck-ci]'),null);
});

test('repository CI editor round-trips separate target rules and rejects duplicate branches',async t=>{
  const app=await loadApp();t.after(app.close);
  app.evaluate("addRepoCIRule('main',{requiredChecks:['Delivery fixture']});addRepoCIRule('docs',{noCIReason:'Documentation only'})");
  assert.deepEqual(JSON.parse(app.evaluate("JSON.stringify(repoCIRules())")),{main:{requiredChecks:['Delivery fixture']},docs:{noCIReason:'Documentation only'}});
  app.evaluate("addRepoCIRule('main',{requiredChecks:['Other']})");
  assert.throws(()=>app.evaluate("repoCIRules()"),/唯一目标分支|unique target/);
});
