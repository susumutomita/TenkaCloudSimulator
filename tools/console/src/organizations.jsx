import React, {useEffect, useRef, useState} from "react";
import {useLocale} from "./i18n.jsx";
import {organizationsCaller, readOrganization, waitForAccount} from "./organizations.mjs";
import Alert from "@cloudscape-design/components/alert";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import Container from "@cloudscape-design/components/container";
import FormField from "@cloudscape-design/components/form-field";
import Header from "@cloudscape-design/components/header";
import Input from "@cloudscape-design/components/input";
import KeyValuePairs from "@cloudscape-design/components/key-value-pairs";
import Modal from "@cloudscape-design/components/modal";
import Select from "@cloudscape-design/components/select";
import SpaceBetween from "@cloudscape-design/components/space-between";
import Table from "@cloudscape-design/components/table";
import Textarea from "@cloudscape-design/components/textarea";

function Picker({label, value, items, onChange, disabled}) {
  const options=items.map(row=>({label:row.Name || row.Id, value:row.Id, description:row.Id}));
  return <FormField label={label}><Select options={options} selectedOption={options.find(x=>x.value===value)||null}
    onChange={({detail})=>onChange(detail.selectedOption.value)} disabled={disabled}/></FormField>;
}

export default function Organizations({request, region, onSaving}) {
  const {t}=useLocale();
  const [view,setView]=useState(null),[parent,setParent]=useState(""),[target,setTarget]=useState(""),[revision,refresh]=useState(0);
  const [error,setError]=useState(""),[busy,setBusy]=useState(false),[notice,setNotice]=useState("");
  const [member,setMember]=useState(""),[policy,setPolicy]=useState(""),[confirm,setConfirm]=useState(null);
  const [unitName,setUnitName]=useState(""),[email,setEmail]=useState(""),[name,setName]=useState("");
  const [policyName,setPolicyName]=useState(""),[content,setContent]=useState(""),[lookup,setLookup]=useState("");
  const writer=useRef(null);
  useEffect(()=>{
    const read=new AbortController();
    setView(null); setError(""); setConfirm(null);
    readOrganization(organizationsCaller(request,region,read.signal),parent,target).then(result=>{
      if(!read.signal.aborted)setView(result);
    }).catch(err=>{if(!read.signal.aborted)setError(err.message)});
    return ()=>read.abort();
  },[request,region,parent,target,revision]);
  useEffect(()=>()=>{writer.current?.abort();onSaving?.(false)},[request,region,onSaving]);
  function navigate(id) { setTarget("");setParent(id);setMember("");setPolicy("");setConfirm(null);setNotice(""); }
  async function write(action) {
    if(writer.current)return;
    const own=new AbortController();writer.current=own;setBusy(true);onSaving?.(true);setError("");setNotice("");setConfirm(null);
    try {
      const message=await action(organizationsCaller(request,region,own.signal),own.signal);
      if(!own.signal.aborted){setNotice(message || "");refresh(v=>v+1)}
    } catch(err){if(!own.signal.aborted)setError(err.message)}
    finally{if(writer.current===own){writer.current=null;if(!own.signal.aborted){setBusy(false);onSaving?.(false)}}}
  }
  function mutation(op,args,done){
    return write(async(call,signal)=>{await call(op,args);if(!signal.aborted)done?.();return op});
  }
  function confirmAction(op,args,id,done){setConfirm({op,args,id,done})}
  const field=(label,value,change)=><FormField label={label}><Input value={value} disabled={busy} onChange={({detail})=>change(detail.value)}/></FormField>;
  const selected=view?.node?.Id, actualTarget=target||selected;
  const row=view?.policies?.find(p=>p.Id===policy),direct=view?.applied?.some(p=>p.Id===policy);
  const chosen=view?.members?.find(a=>a.Id===member);
  const available=view?.mode==="directory";
  return <SpaceBetween size="m">
    <Header variant="h1" actions={<Button disabled={busy} onClick={()=>refresh(v=>v+1)}>{t("Refresh","更新")}</Button>}>AWS Organizations</Header>
    {error&&<Alert type="error">{error}</Alert>}{notice&&<Alert type="success">{notice}</Alert>}
    {!view&&!error&&<Box>{t("Loading organization","組織を読み込み中")}</Box>}
    {view?.mode==="empty"&&<Container header={<Header variant="h2">{t("No organization","組織がありません")}</Header>}>
      <Button variant="primary" disabled={busy} onClick={()=>mutation("CreateOrganization",{FeatureSet:"ALL"})}>{t("Create organization","組織を作成")}</Button></Container>}
    {view?.org&&<Container header={<Header variant="h2">{t("Organization","組織")}</Header>}>
      <KeyValuePairs items={[{label:t("Organization ID","組織 ID"),value:view.org.Id},{label:t("Management account","管理アカウント"),value:view.org.MasterAccountId}]}/></Container>}
    {view?.mode==="identity"&&<Container header={<Header variant="h2">{t("Member account","メンバーアカウント")}</Header>}><SpaceBetween size="s">
      {field(t("Your account ID","自身のアカウント ID"),lookup,setLookup)}
      <Button disabled={busy||!lookup} onClick={()=>write(async call=>{const {Account}=await call("DescribeAccount",{AccountId:lookup});return [Account.Name,Account.Id,Account.State].join(" · ")})}>{t("Describe account","アカウントを表示")}</Button>
    </SpaceBetween></Container>}
    {available&&<>
      <Container header={<Header variant="h2">{view.node.Name} · {selected}</Header>}><SpaceBetween size="s">
        <Button disabled={busy||selected===view.root.Id} onClick={()=>navigate(view.root.Id)}>{t("Organization root","組織ルート")}</Button>
        <Table variant="embedded" items={view.units} header={<Header variant="h3">{t("Organizational units","組織単位")}</Header>} empty={t("No organizational units","組織単位がありません")}
          columnDefinitions={[{id:"name",header:t("Name","名前"),cell:u=><Button variant="link" disabled={busy} onClick={()=>navigate(u.Id)}>{u.Name}</Button>},{id:"id",header:"ID",cell:u=>u.Id}]}/>
        {field(t("New unit name","新しい組織単位名"),unitName,setUnitName)}
        <Button disabled={busy||!unitName.trim()} onClick={()=>mutation("CreateOrganizationalUnit",{ParentId:selected,Name:unitName},()=>setUnitName(""))}>{t("Create organizational unit","組織単位を作成")}</Button>
        {selected!==view.root.Id&&<Button disabled={busy||!!view.units.length||!!view.accounts.length} onClick={()=>confirmAction("DeleteOrganizationalUnit",{OrganizationalUnitId:selected},selected,()=>navigate(view.root.Id))}>{t("Delete empty unit","空の組織単位を削除")}</Button>}
      </SpaceBetween></Container>
      <Container header={<Header variant="h2">{t("Accounts","アカウント")}</Header>}><SpaceBetween size="s">
        <Table variant="embedded" items={view.accounts} empty={t("No accounts in this parent","この親にアカウントはありません")}
          columnDefinitions={[{id:"id",header:"ID",cell:a=>a.Id},{id:"name",header:t("Name","名前"),cell:a=>a.Name||"—"},{id:"state",header:t("State","状態"),cell:a=>a.State}]}/>
        {field(t("New account name","新しいアカウント名"),name,setName)}{field(t("Account email","メールアドレス"),email,setEmail)}
        <Button disabled={busy||!name.trim()||!email.trim()} onClick={()=>write(async(call,signal)=>{
          const {CreateAccountStatus}=await call("CreateAccount",{AccountName:name,Email:email});
          const status=await waitForAccount(call,CreateAccountStatus.Id,signal);
          if(!signal.aborted){setName("");setEmail("")}return status.AccountId
        })}>{t("Create member account","メンバーアカウントを作成")}</Button>
        <Picker label={t("Member to manage","管理するメンバー")} items={view.members.filter(a=>a.Id!==view.org.MasterAccountId)} value={member} onChange={setMember} disabled={busy}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy||!chosen||view.accounts.some(a=>a.Id===member)} onClick={()=>write(async call=>{
            const parents=await call("ListParents",{ChildId:member});if(parents.Parents?.length!==1)throw Error("Invalid membership");
            await call("MoveAccount",{AccountId:member,SourceParentId:parents.Parents[0].Id,DestinationParentId:selected});return member
          })}>{t("Move member here","ここに移動")}</Button>
          <Button disabled={busy||!chosen} onClick={()=>confirmAction("RemoveAccountFromOrganization",{AccountId:member},member,()=>{setMember("");setTarget("")})}>{t("Remove member","メンバーを除外")}</Button>
        </SpaceBetween>
      </SpaceBetween></Container>
      <Container header={<Header variant="h2">{t("Service control policies","サービスコントロールポリシー")}</Header>}><SpaceBetween size="s">
        <Picker label={t("Policy target","適用先")} items={[view.node,...view.accounts]} value={actualTarget} onChange={setTarget} disabled={busy}/>
        <Table variant="embedded" items={view.applied} empty={t("No policies","ポリシーがありません")} header={<Header variant="h3">{t("Direct attachments","直接割り当て")}</Header>}
          columnDefinitions={[{id:"policy",header:t("Policy name","ポリシー名"),cell:p=>p.Name},{id:"id",header:"ID",cell:p=>p.Id}]}/>
        <Picker label={t("Organization policy","組織ポリシー")} items={view.policies} value={policy} onChange={setPolicy} disabled={busy}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy||!row||direct} onClick={()=>mutation("AttachPolicy",{PolicyId:policy,TargetId:actualTarget})}>{t("Attach policy","ポリシーを割り当て")}</Button>
          <Button disabled={busy||!row||!direct||view.applied.length<=1} onClick={()=>mutation("DetachPolicy",{PolicyId:policy,TargetId:actualTarget})}>{t("Detach policy","ポリシーを解除")}</Button>
          <Button disabled={busy||!row||row.AwsManaged} onClick={()=>confirmAction("DeletePolicy",{PolicyId:policy},policy,()=>setPolicy(""))}>{t("Delete policy","ポリシーを削除")}</Button>
        </SpaceBetween>
        {field(t("New policy name","新しいポリシー名"),policyName,setPolicyName)}
        <FormField label={t("SCP document","SCP 文書")} description={t("Allow or Deny. Use Resource * and the supported Organizations read actions.","Effect は Allow / Deny、Resource は *、Action は対応する Organizations 読み取りです。")}><Textarea value={content} disabled={busy} onChange={({detail})=>setContent(detail.value)}/></FormField>
        <Button disabled={busy||!policyName.trim()||!content.trim()} onClick={()=>mutation("CreatePolicy",{Type:"SERVICE_CONTROL_POLICY",Name:policyName,Description:"",Content:content},()=>{setPolicyName("");setContent("")})}>{t("Create policy","ポリシーを作成")}</Button>
      </SpaceBetween></Container>
      <Button disabled={busy||selected!==view.root.Id||view.units.length>0||view.members.length>1||view.policies.some(p=>!p.AwsManaged)} onClick={()=>confirmAction("DeleteOrganization",{},view.org.Id,()=>navigate(""))}>{t("Delete organization","組織を削除")}</Button>
    </>}
    {confirm&&<Modal visible header={confirm.op} onDismiss={()=>setConfirm(null)} footer={<Box float="right"><SpaceBetween direction="horizontal" size="s">
      <Button onClick={()=>setConfirm(null)}>{t("Cancel","キャンセル")}</Button><Button variant="primary" onClick={()=>mutation(confirm.op,confirm.args,confirm.done)}>{t("Confirm","確認")}</Button>
    </SpaceBetween></Box>}>{confirm.id}</Modal>}
  </SpaceBetween>;
}
