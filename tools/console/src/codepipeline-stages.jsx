import React from 'react';
import Alert from '@cloudscape-design/components/alert';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';

export default function CodePipelineStages({stages}) {
  const {t}=useLocale();
  const title=t('Saved stages and actions','保存済みのステージとアクション');
  return <section aria-label={title}>
    <Container header={<Header variant="h2" description={t(
      'From GetPipeline. Execution state is listed separately, from GetPipelineState.',
      'GetPipeline の保存内容です。実行の状態は GetPipelineState の結果として別に表示します。',
    )}>{title}</Header>}>
      {stages?<SpaceBetween size="m">{stages.map(stage=>
        <Table key={stage.name} variant="embedded" trackBy="name" items={stage.actions}
          ariaLabels={{tableLabel:t('Actions for ','アクション: ')+stage.name}}
          header={<Header variant="h3">{stage.name}</Header>}
          columnDefinitions={[
            {id:'name',header:t('Action','アクション'),cell:action=>action.name},
            {id:'category',header:t('Category','カテゴリ'),cell:action=>action.category},
            {id:'provider',header:t('AWS provider','AWS プロバイダー'),cell:action=>action.provider},
            {id:'run-order',header:t('Saved run order','保存された実行順'),cell:action=>action.runOrder??t('Not set','未設定')},
          ]}/>
      )}</SpaceBetween>:<Alert type="error">{t('Saved stage details could not be verified.','保存されたステージの詳細を確認できませんでした。')}</Alert>}
    </Container>
  </section>;
}
