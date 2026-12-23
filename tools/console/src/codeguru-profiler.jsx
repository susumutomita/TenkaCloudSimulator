import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {canNext, canPrevious, collectPages, errorText, frameRows, groupNames, groupPath, groupsPath, latestOnly, openListing, parseBody, periods, profilePath, readListingPage, serviceRequest, timeText} from './codeguru-profiler.mjs';

// Aggregated profiles of the profiling groups in one Region. Agents post profiles through
// PostAgentProfile; this panel lists the aggregates with ListProfileTimes and reads one with GetProfile.
export default function CodeGuruProfiles({region, request}) {
  const {t} = useLocale();
  const [groups, setGroups] = useState([]);
  const [groupsError, setGroupsError] = useState('');
  const [groupsNote, setGroupsNote] = useState('');
  const [group, setGroup] = useState('');
  const [status, setStatus] = useState(null);
  const [period, setPeriod] = useState('PT1H');
  const [times, setTimes] = useState([]);
  const [listing, setListing] = useState(null);
  const [timesError, setTimesError] = useState('');
  const [chosen, setChosen] = useState([]);
  const [frames, setFrames] = useState([]);
  const [profileError, setProfileError] = useState('');
  const [loading, setLoading] = useState({groups: false, times: false, profile: false});
  const loaders = useRef({groups: latestOnly(), times: latestOnly(), profile: latestOnly()});
  useEffect(() => () => Object.values(loaders.current).forEach(loader => loader.stop()), []);

  const call = useCallback(async (path, signal, headers) => {
    const {path: target, options} = serviceRequest(path, region, headers);
    const response = await request(target, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);

  // Each section owns its loader, its error and its busy flag; a later load drops an earlier one's result.
  async function load(section, work, onError) {
    const {signal, live} = loaders.current[section].start();
    setLoading(value => ({...value, [section]: true}));
    try {
      await work(signal, live);
    } catch (error) {
      if (live() && error.name !== 'AbortError') onError(error.message);
    } finally {
      if (live()) setLoading(value => ({...value, [section]: false}));
    }
  }

  const loadGroups = () => load('groups', async (signal, live) => {
    const {pages, truncated} = await collectPages(token => call(groupsPath(token), signal));
    if (!live()) return;
    setGroupsError('');
    setGroups(groupNames(pages));
    setGroupsNote(truncated ? t('More profiling groups exist than are shown.', '表示しきれない数のプロファイリンググループがあります。') : '');
  }, setGroupsError);

  // Every page of a listing is read with the window the listing was opened with.
  const loadTimes = (current, index) => load('times', async (signal, live) => {
    const described = await call(groupPath(current.name), signal);
    if (!live()) return;
    setStatus(described.profilingStatus || {});
    const page = await readListingPage(call, current, index, signal);
    if (!live()) return;
    setTimesError('');
    setTimes(page.items);
    setListing(page.listing);
  }, message => {setTimesError(message); setTimes([]);});

  const loadProfile = (name, chosenPeriod, start) => load('profile', async (signal, live) => {
    const body = await call(profilePath(name, start, chosenPeriod), signal, {Accept: 'application/json'});
    if (!live()) return;
    setProfileError('');
    setFrames(frameRows(body.callgraph));
  }, message => {setProfileError(message); setFrames([]);});

  useEffect(() => {loadGroups();}, [region]);

  // A new group or period clears everything shown for the previous one before loading.
  const choose = (name, chosenPeriod) => {
    loaders.current.times.stop(); loaders.current.profile.stop();
    setLoading(value => ({...value, times: false, profile: false}));
    setGroup(name); setPeriod(chosenPeriod); setStatus(null); setTimes([]);
    setChosen([]); setFrames([]); setTimesError(''); setProfileError('');
    const opened = name ? openListing(name, chosenPeriod, Date.now()) : null;
    setListing(opened);
    if (opened) loadTimes(opened, 0);
  };
  const pick = items => {
    loaders.current.profile.stop();
    setChosen(items); setFrames([]); setProfileError('');
    setLoading(value => ({...value, profile: false}));
    if (items[0]) loadProfile(group, period, items[0].start);
  };
  // Next and Previous keep the listing's window; only the page index changes.
  const turn = index => {
    if (!listing) return;
    loaders.current.profile.stop();
    setChosen([]); setFrames([]); setProfileError('');
    loadTimes(listing, index);
  };

  const groupOptions = groups.map(name => ({value: name, label: name}));
  return <Container header={<Header variant="h2" description={t('Aggregated profiles built from the profiles agents post with PostAgentProfile. Recommendations and findings are not computed.', 'エージェントが PostAgentProfile で送信したプロファイルから作る集約プロファイルです。推奨事項と検出結果は計算しません。')}
    actions={<Button iconName="refresh" loading={loading.groups} onClick={() => {loadGroups(); if (group) choose(group, period);}}>{t('Refresh', '更新')}</Button>}>{t('Aggregated profiles', '集約プロファイル')}</Header>}>
    <SpaceBetween size="m">
      {groupsError && <Alert type="error" header={t('Profiling groups could not be listed', 'プロファイリンググループを一覧できません')}>{groupsError}</Alert>}
      {groupsNote && <Alert type="warning">{groupsNote}</Alert>}
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Profiling group', 'プロファイリンググループ')}>
          <Select selectedOption={group ? {value: group, label: group} : null} options={groupOptions} disabled={loading.groups}
            placeholder={groupOptions.length ? t('Choose a profiling group', 'プロファイリンググループを選択') : t('No profiling groups', 'プロファイリンググループはありません')}
            onChange={({detail}) => choose(detail.selectedOption.value, period)}/>
        </FormField>
        <FormField label={t('Aggregation period', '集約期間')}>
          <Select selectedOption={{value: period, label: period}} options={periods.map(value => ({value, label: value}))}
            onChange={({detail}) => choose(group, detail.selectedOption.value)}/>
        </FormField>
      </SpaceBetween>
      {group && status && <KeyValuePairs columns={2} items={[
        {label: t('Last agent configuration', '最後のエージェント設定'), value: timeText(status.latestAgentOrchestratedAt)},
        {label: t('Last profile received', '最後に受信したプロファイル'), value: timeText(status.latestAgentProfileReportedAt)}]}/>}
      {timesError && <Alert type="error" header={t('Profile times could not be listed', 'プロファイル時刻を一覧できません')}>{timesError}</Alert>}
      {group && <SelectableTable label={t('Profile times', 'プロファイル時刻')} rowName={item => timeText(item.start)}
        items={times} trackBy="start" selectedItems={chosen} loading={loading.times}
        loadingText={t('Loading profile times', 'プロファイル時刻を読み込み中')}
        onSelectionChange={({detail}) => pick(detail.selectedItems)}
        header={<Header variant="h3" description={t('Aggregates of the last 7 days, newest first.', '過去 7 日間の集約、新しい順')}
          actions={<SpaceBetween direction="horizontal" size="xs">
            <Button disabled={loading.times || !canPrevious(listing)} onClick={() => turn(listing.index - 1)}>{t('Previous', '前へ')}</Button>
            <Button disabled={loading.times || !canNext(listing)} onClick={() => turn(listing.index + 1)}>{t('Next', '次へ')}</Button>
          </SpaceBetween>}>{t('Profile times', 'プロファイル時刻')}</Header>}
        empty={<Box textAlign="center">{t('No aggregated profiles in this period', 'この期間の集約プロファイルはありません')}</Box>}
        columnDefinitions={[{id: 'start', header: t('Start (UTC)', '開始 (UTC)'), cell: item => timeText(item.start), minWidth: 200}]}/>}
      {profileError && <Alert type="error" header={t('The profile could not be read', 'プロファイルを読み込めません')}>{profileError}</Alert>}
      {chosen[0] && <Table items={frames} trackBy="path" loading={loading.profile} loadingText={t('Loading profile', 'プロファイルを読み込み中')}
        header={<Header variant="h3" description={t('Frames by inclusive sample count, at most 50.', '包含サンプル数の多いフレーム（最大 50 件）')}>{t('Hot frames', 'ホットフレーム')}</Header>}
        empty={<Box textAlign="center">{t('No samples', 'サンプルはありません')}</Box>}
        columnDefinitions={[
          {id: 'frame', header: t('Frame', 'フレーム'), cell: item => <span title={item.path}>{item.frame}</span>, minWidth: 220},
          {id: 'path', header: t('Stack', 'スタック'), cell: item => item.path, minWidth: 280},
          {id: 'total', header: t('Inclusive samples', '包含サンプル'), cell: item => item.total, minWidth: 140},
          {id: 'self', header: t('Self samples', '自己サンプル'), cell: item => item.self, minWidth: 120}]}/>}
    </SpaceBetween>
  </Container>;
}
