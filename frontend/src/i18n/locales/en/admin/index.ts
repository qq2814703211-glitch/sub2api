import overview from './overview'
import channels from './channels'
import accounts from './accounts'
import resources from './resources'
import ops from './ops'
import settings from './settings'
import audit from './audit'
import modelPricingSync from './modelPricingSync'
import promptAudit from './promptAudit'
import plugins from './plugins'

import upstreamMonitor from './upstreamMonitor'

export default {
  ...upstreamMonitor,
  ...overview,
  ...channels,
  ...accounts,
  ...resources,
  ...ops,
  ...settings,
  ...audit,
  ...modelPricingSync,
  ...promptAudit,
  ...plugins,
}
