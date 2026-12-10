import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {createController, describeAdjustment} from './autoscaling-groups.mjs';

const emptyForm = {name: '', launch: '', min: '0', max: '1'};

export default function AutoScalingGroups({request, region}) {
  const {t} = useLocale();
  const controller = useRef(null);
  const [view, setView] = useState(null);
  const [capacity, setCapacity] = useState('');
  const [honor, setHonor] = useState(false);
  const [policy, setPolicy] = useState(null);
  const [metric, setMetric] = useState('');
  const [threshold, setThreshold] = useState('');
  const [form, setForm] = useState(emptyForm);
  useEffect(() => {
    const created = createController(request, region, setView);
    controller.current = created;
    setView(created.state());
    created.loadGroups();
    return () => created.close();
  }, [request, region]);
  if (!view) return null;
  const selected = view.groups.find(item => item.name === view.selected) || null;
  const chosen = view.policies.includes(policy) ? policy : null;
  const disabled = view.writing || view.groupsLoading;
  const choose = name => {setPolicy(null); setCapacity(''); setMetric(''); setThreshold(''); controller.current.select(name);};
  return <Container header={<Header variant="h2" description={t('Groups keep sizes only: the simulator launches no instance, so Instances is always empty.', 'グループはサイズだけを保持します。シミュレーターはインスタンスを起動しないため、Instances は常に空です。')}
      actions={<Button iconName="refresh" disabled={disabled} onClick={() => controller.current.loadGroups()}>{t('Refresh', '更新')}</Button>}>
      {t('Auto Scaling groups', 'Auto Scaling グループ')} ({view.groups.length})</Header>}>
    <SpaceBetween size="m">
      {view.groupsError && <Alert type="error" header={t('Groups could not be loaded', 'グループを読み込めませんでした')}>{view.groupsError}</Alert>}
      {view.truncated && <Alert type="warning">{t('Only the first groups are shown.', '先頭のグループのみ表示しています。')}</Alert>}
      <Table loading={view.groupsLoading} loadingText={t('Loading groups', 'グループを読み込んでいます')} items={view.groups} trackBy="name" selectionType="single"
        selectedItems={selected ? [selected] : []} onSelectionChange={({detail}) => choose(detail.selectedItems[0]?.name || null)}
        ariaLabels={{selectionGroupLabel: t('Auto Scaling groups', 'Auto Scaling グループ'), itemSelectionLabel: (_, item) => item.name}}
        empty={<Box textAlign="center" color="inherit">{t('No Auto Scaling groups', 'Auto Scaling グループはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name},
          {id: 'launch', header: t('Launch configuration', '起動設定'), minWidth: 170, cell: item => item.launchConfiguration},
          {id: 'desired', header: t('Desired', '希望'), minWidth: 100, cell: item => item.desired},
          {id: 'min', header: t('Minimum', '最小'), minWidth: 100, cell: item => item.min},
          {id: 'max', header: t('Maximum', '最大'), minWidth: 100, cell: item => item.max},
          {id: 'instances', header: t('Instances', 'インスタンス'), minWidth: 110, cell: item => item.instances},
        ]}/>
      {view.writeError && <Alert type="error" header={t('The change was refused', '変更は拒否されました')}>{view.writeError}</Alert>}
      {view.notice && <Alert type="success">{t('Done: ', '完了: ') + view.notice}</Alert>}
      {selected && <SpaceBetween size="s">
        <Header variant="h3">{selected.name}</Header>
        <SpaceBetween direction="horizontal" size="s" alignItems="end">
          <FormField label={t('Desired capacity', '希望するキャパシティ')} description={`${selected.min} - ${selected.max}`}>
            <Input type="number" value={capacity} disabled={disabled} onChange={({detail}) => setCapacity(detail.value)}/></FormField>
          <Checkbox checked={honor} disabled={disabled} onChange={({detail}) => setHonor(detail.checked)}>{t('Honor cooldown', 'クールダウンを考慮')}</Checkbox>
          <Button disabled={disabled || capacity === ''} onClick={() => controller.current.setDesired(capacity, honor).then(ok => {if (ok) setCapacity('');})}>{t('Set desired capacity', '希望するキャパシティを設定')}</Button>
        </SpaceBetween>
        {view.policiesError && <Alert type="error" header={t('Scaling policies could not be loaded', 'スケーリングポリシーを読み込めませんでした')}>{view.policiesError}</Alert>}
        {view.policiesTruncated && <Alert type="warning">{t('Only the first policies are shown.', '先頭のポリシーのみ表示しています。')}</Alert>}
        <Table loading={view.policiesLoading} loadingText={t('Loading scaling policies', 'スケーリングポリシーを読み込んでいます')} items={view.policies} trackBy="arn" variant="embedded" selectionType="single"
          selectedItems={chosen ? [chosen] : []} onSelectionChange={({detail}) => setPolicy(detail.selectedItems[0] || null)}
          ariaLabels={{selectionGroupLabel: t('Scaling policies', 'スケーリングポリシー'), itemSelectionLabel: (_, item) => item.name}}
          header={<Header variant="h3">{t('Scaling policies', 'スケーリングポリシー')} ({view.policies.length})</Header>}
          empty={<Box textAlign="center" color="inherit">{t('No scaling policies', 'スケーリングポリシーはありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 150, cell: item => item.name},
            {id: 'type', header: t('Type', 'タイプ'), minWidth: 130, cell: item => item.type},
            {id: 'adjustment', header: t('Adjustment', '調整'), minWidth: 220, cell: item => describeAdjustment(item)},
            {id: 'enabled', header: t('State', '状態'), minWidth: 110, cell: item => <StatusIndicator type={item.enabled ? 'success' : 'stopped'}>{item.enabled ? t('Enabled', '有効') : t('Disabled', '無効')}</StatusIndicator>},
          ]}/>
        {chosen && <SpaceBetween direction="horizontal" size="s" alignItems="end">
          {chosen.type === 'StepScaling' && <FormField label={t('Metric value', 'メトリクス値')}><Input type="number" value={metric} disabled={disabled} onChange={({detail}) => setMetric(detail.value)}/></FormField>}
          {chosen.type === 'StepScaling' && <FormField label={t('Breach threshold', 'しきい値')}><Input type="number" value={threshold} disabled={disabled} onChange={({detail}) => setThreshold(detail.value)}/></FormField>}
          <Button disabled={disabled} onClick={() => controller.current.execute(chosen, {metric, threshold, honor})}>{t('Execute policy', 'ポリシーを実行')}</Button>
        </SpaceBetween>}
      </SpaceBetween>}
      <form onSubmit={event => {event.preventDefault(); controller.current.create(form).then(ok => {if (ok) setForm(emptyForm);});}}>
        <SpaceBetween size="s">
          <Header variant="h3">{t('Create Auto Scaling group', 'Auto Scaling グループを作成')}</Header>
          {[['name', 'Group name', 'グループ名'], ['launch', 'Launch configuration name', '起動設定名'], ['min', 'Minimum size', '最小サイズ'], ['max', 'Maximum size', '最大サイズ']].map(([key, en, ja]) =>
            <FormField key={key} label={t(en, ja)}><Input value={form[key]} disabled={disabled} onChange={({detail}) => setForm(current => ({...current, [key]: detail.value}))}/></FormField>)}
          <Button variant="primary" formAction="submit" disabled={disabled}>{t('Create Auto Scaling group', 'Auto Scaling グループを作成')}</Button>
        </SpaceBetween>
      </form>
    </SpaceBetween>
  </Container>;
}
