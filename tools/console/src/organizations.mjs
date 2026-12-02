const policyType = "SERVICE_CONTROL_POLICY";

export function organizationsCaller(request, region, signal) {
  return async (operation, input = {}) => {
    const response = await request("/", {
      method: "POST", signal, redirect: "error",
      headers: {
        "Content-Type": "application/x-amz-json-1.1",
        "X-Amz-Target": "AWSOrganizationsV20161128." + operation,
        "X-Simulator-Region": region,
      },
      body: JSON.stringify(input),
    });
    return response.json();
  };
}

async function all(call, operation, field, args = {}) {
  const items = [], tokens = new Set();
  let next;
  do {
    const page = await call(operation, next ? {...args, NextToken: next} : args);
    if (!Array.isArray(page[field])) throw Error("Invalid " + operation + " response.");
    items.push(...page[field]);
    next = page.NextToken;
    if (next && (tokens.has(next) || tokens.size >= 64)) throw Error("Invalid Organizations page sequence.");
    if (next) tokens.add(next);
  } while (next);
  return items;
}

export async function readOrganization(call, parent, target) {
  let org;
  try {
    org = (await call("DescribeOrganization")).Organization;
  } catch (error) {
    if (error.code === "AWSOrganizationsNotInUseException") return {mode: "empty"};
    throw error;
  }
  if (!org?.Id || !org.MasterAccountId) throw Error("Invalid organization identity.");
  let roots;
  try {
    roots = await all(call, "ListRoots", "Roots");
  } catch (error) {
    if (error.code === "AccessDeniedException") return {mode: "identity", org};
    throw error;
  }
  if (roots.length !== 1 || !roots[0].Id) throw Error("Invalid organization root.");
  const root = roots[0], selected = parent || root.Id;
  const node = selected === root.Id ? root : (await call("DescribeOrganizationalUnit", {OrganizationalUnitId:selected})).OrganizationalUnit;
  if (node?.Id !== selected) throw Error("Invalid organizational unit.");
  const [units, accounts, members, policies, applied] = await Promise.all([
    all(call, "ListOrganizationalUnitsForParent", "OrganizationalUnits", {ParentId:selected}),
    all(call, "ListAccountsForParent", "Accounts", {ParentId:selected}),
    all(call, "ListAccounts", "Accounts"),
    all(call, "ListPolicies", "Policies", {Filter: policyType}),
    all(call, "ListPoliciesForTarget", "Policies", {TargetId:target || selected, Filter:policyType}),
  ]);
  return {mode:"directory",org,root,node,units,accounts,members,policies,applied};
}

export async function waitForAccount(call, id, signal) {
  for (let i=0; i<35; i++) {
    if (signal.aborted) throw Error("Account read cancelled.");
    const result=(await call("DescribeCreateAccountStatus",{CreateAccountRequestId:id})).CreateAccountStatus;
    if (result?.Id !== id) throw Error("Invalid account request identity.");
    if (result.State !== "IN_PROGRESS") {
      if (result.State === "SUCCEEDED" && result.AccountId) return result;
      throw Error(result.FailureReason || "Invalid account request state.");
    }
    await new Promise(resolve => setTimeout(resolve, 250));
  }
  throw Error("Account creation is still pending. Request " + id);
}
