/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { Response } from 'miragejs';
import { collection, body, plain, error, json, inNamespace } from './util';

// Mirage routes of deployments per region. While norcaDeployments has
// records (Deployment JSON plus Region and Allocations), the deployment
// routes answer from it, per ?region=; otherwise they keep the behaviour of
// the inherited routes (Ember Data shaped deployment models).

function own(db) {
  const c = collection(db, 'norcaDeployments');
  return c.length ? c : null;
}

function inRegion(record, request) {
  const region = request.queryParams.region;
  return !region || (record.Region || 'global') === region;
}

function strip(record) {
  // eslint-disable-next-line no-unused-vars
  const { Region, Allocations, ...rest } = plain(record);
  return rest;
}

export default function registerDeploymentRoutes(server) {
  server.get('/deployments', function (schema, request) {
    const namespace = request.queryParams.namespace || 'default';
    const mine = own(schema.db);
    if (mine)
      return json(
        mine
          .where((d) => inRegion(d, request) && inNamespace(d, namespace))
          .map(strip)
      );
    const { deployments, jobs } = schema;
    return this.serialize(deployments.all())
      .map((deployment) => ({
        ...deployment,
        Namespace:
          deployment.Namespace ||
          jobs.find(deployment.JobID)?.namespaceId ||
          'default',
      }))
      .filter((d) => namespace === '*' || d.Namespace === namespace);
  });

  server.get('/deployment/allocations/:id', function (schema, request) {
    const mine = own(schema.db);
    if (mine) {
      const d = mine.findBy({ ID: request.params.id });
      return json(d?.Allocations || []);
    }
    const job = schema.jobs.find(
      schema.deployments.find(request.params.id).jobId
    );
    const allocations = schema.allocations.where({ jobId: job.id });
    return this.serialize(allocations.slice(0, 3));
  });

  server.get('/deployment/:id', function (schema, request) {
    const mine = own(schema.db);
    if (mine) {
      const d = mine.where(
        (x) => x.ID === request.params.id && inRegion(x, request)
      )[0];
      return d ? json(strip(d)) : error(404, 'deployment not found');
    }
    return this.serialize(schema.deployments.find(request.params.id));
  });

  server.get('/job/:id/deployment', function (schema, request) {
    const mine = own(schema.db);
    if (mine) {
      const namespace = request.queryParams.namespace || 'default';
      const d = mine
        .where(
          (x) =>
            x.JobID === request.params.id &&
            inRegion(x, request) &&
            inNamespace(x, namespace)
        )
        .sort((a, b) => b.CreateIndex - a.CreateIndex)[0];
      return d ? json(strip(d)) : new Response(200, {}, 'null');
    }
    const deployment = schema.deployments.where({ jobId: request.params.id })
      .models[0];
    return deployment
      ? this.serialize(deployment)
      : new Response(200, {}, 'null');
  });

  // The actions answer from norcaDeployments when it has records. Otherwise
  // they change a deployment model only when it has an approval gate (run
  // and fail decide it); for the others they keep answering 204 without a
  // change, as before.
  const act = (name, change) =>
    function (schema, request) {
      const mine = own(schema.db);
      const model = mine ? null : schema.deployments.find(request.params.id);
      if (!mine && !model?.gate) return new Response(204, {}, '');
      const d = mine
        ? mine.where((x) => x.ID === request.params.id)[0]
        : {
            ID: model.id,
            Status: model.status,
            StatusDescription: model.statusDescription,
            Gate: model.gate,
            ModifyIndex: model.modifyIndex,
          };
      if (!d) return error(404, 'deployment not found');
      const payload = body(request);
      if (payload.DeploymentID && payload.DeploymentID !== d.ID)
        return error(400, 'Deployment ID does not match');
      const result = change(d, payload, accessorOf(schema, request));
      if (typeof result === 'string') return error(500, result);
      const modifyIndex = (d.ModifyIndex || 0) + 1;
      if (mine) {
        mine.update(d.id, { ...result, ModifyIndex: modifyIndex });
      } else {
        const update = { modifyIndex };
        if ('Status' in result) update.status = result.Status;
        if ('StatusDescription' in result)
          update.statusDescription = result.StatusDescription;
        if ('Gate' in result) update.gate = result.Gate;
        model.update(update);
      }
      return json({
        EvalID: `eval-${name}`,
        EvalCreateIndex: 1,
        DeploymentModifyIndex: modifyIndex,
        RevertedJobVersion: null,
        Index: 1,
      });
    };
  const register = (name, change) => {
    server.post(`/deployment/${name}/:id`, act(name, change));
    server.put(`/deployment/${name}/:id`, act(name, change));
  };
  const decided = (d, decision, accessor) => ({
    ...d.Gate,
    Decision: decision,
    DecidedBy: accessor,
    DecidedAt: Date.now() * 1000000,
  });
  // Approve: pending -> running with the decision; a second call on a
  // running deployment is a no-op; a finished or ungated one is an error.
  register('run', (d, p, accessor) => {
    if (!d.Gate) return `deployment ${d.ID} has no approval gate`;
    if (d.Status === 'running') return {};
    if (d.Status !== 'pending')
      return `deployment ${d.ID} is ${d.Status} and cannot be approved`;
    return {
      Status: 'running',
      StatusDescription: 'Deployment is running',
      Gate: decided(d, 'approved', accessor),
    };
  });
  // Reject a pending gated deployment; fail any other one.
  register('fail', (d, p, accessor) =>
    d.Status === 'pending' && d.Gate && !d.Gate.Decision
      ? {
          Status: 'failed',
          StatusDescription: 'Deployment rejected',
          Gate: decided(d, 'rejected', accessor),
        }
      : {
          Status: 'failed',
          StatusDescription: 'Deployment marked as failed',
        }
  );
  register('pause', (d, p) =>
    d.Status === 'pending'
      ? `deployment ${d.ID} is pending: it waits for approval`
      : {
          Status: p.Pause ? 'paused' : 'running',
          StatusDescription: p.Pause
            ? 'Deployment is paused'
            : 'Deployment is running',
        }
  );
  register('promote', (d) => {
    if (d.Status === 'pending')
      return `deployment ${d.ID} is pending: it waits for approval`;
    const groups = {};
    Object.entries(d.TaskGroups || {}).forEach(([k, g]) => {
      groups[k] = { ...g, Promoted: true };
    });
    return { TaskGroups: groups };
  });
}

// The decision's DecidedBy: the accessor ID of the request's token, empty
// without one. (The server records alloc:<allocation ID> for a decision
// through a workload identity; Mirage has no workload identities.)
function accessorOf(schema, request) {
  const secret = request.requestHeaders['X-Nomad-Token'];
  const token = secret && schema.tokens?.findBy({ secretId: secret });
  return token?.accessorId || '';
}

function deployment(region, id, status, extra = {}) {
  return {
    Region: region,
    ID: id,
    Namespace: 'default',
    JobID: 'api',
    JobVersion: 42,
    JobModifyIndex: 100,
    JobSpecModifyIndex: 100,
    JobCreateIndex: 10,
    TaskGroups: {
      web: {
        AutoRevert: true,
        AutoPromote: false,
        ProgressDeadline: 600e9,
        RequireProgressBy: '0001-01-01T00:00:00Z',
        Promoted: false,
        PlacedCanaries: null,
        DesiredCanaries: 0,
        DesiredTotal: 6,
        PlacedAllocs: 6,
        HealthyAllocs: 6,
        UnhealthyAllocs: 0,
      },
    },
    Status: status,
    StatusDescription: '',
    EvalPriority: 50,
    CreateIndex: 200,
    ModifyIndex: 210,
    Allocations: [],
    ...extra,
  };
}

// The token accessor that decided the seeded approved deployment.
export const SEED_APPROVER = 'b2f6c1e0-0000-4000-8000-00000000a11c';

/**
 * Seeds deployments of the regions: a running deployment of job web in
 * eu-west, one of job api v42 in us-east with canaries that wait for
 * promotion, a finished deployment of worker in eu-west, and in eu-west the
 * deployments of the gated job billing: v8 waits for approval, v7 was
 * approved and succeeded.
 */
export function seedDeployments(server) {
  const c = collection(server.db, 'norcaDeployments');
  c.insert(
    deployment('eu-west', 'd-eu-0000-0000-0000-000000000001', 'running', {
      JobID: 'web',
      JobVersion: 3,
      StatusDescription: 'Deployment is running',
    })
  );
  c.insert(
    deployment('us-east', 'd-us-0000-0000-0000-000000000002', 'running', {
      StatusDescription: 'Deployment is running but requires manual promotion',
      TaskGroups: {
        web: {
          AutoRevert: true,
          AutoPromote: false,
          ProgressDeadline: 600e9,
          Promoted: false,
          PlacedCanaries: ['a1', 'a2'],
          DesiredCanaries: 2,
          DesiredTotal: 6,
          PlacedAllocs: 4,
          HealthyAllocs: 3,
          UnhealthyAllocs: 0,
        },
      },
      Allocations: [
        {
          ID: 'a1000000-0000-0000-0000-000000000001',
          Name: 'api.web[0]',
          TaskGroup: 'web',
          NodeName: 'us-client-1',
          ClientStatus: 'running',
          DeploymentStatus: { Healthy: true, Canary: true },
          JobVersion: 42,
        },
      ],
    })
  );
  c.insert(
    deployment('eu-west', 'd-wk-0000-0000-0000-000000000004', 'successful', {
      JobID: 'worker',
      JobVersion: 17,
      StatusDescription: 'Deployment completed successfully',
      CreateIndex: 150,
    })
  );
  const now = Date.now();
  c.insert(
    deployment('eu-west', 'd-bl-0000-0000-0000-000000000008', 'pending', {
      JobID: 'billing',
      JobVersion: 8,
      StatusDescription: 'Deployment is waiting for approval',
      CreateIndex: 230,
      TaskGroups: {
        web: {
          AutoRevert: true,
          AutoPromote: false,
          ProgressDeadline: 600e9,
          Promoted: false,
          PlacedCanaries: null,
          DesiredCanaries: 0,
          DesiredTotal: 3,
          PlacedAllocs: 0,
          HealthyAllocs: 0,
          UnhealthyAllocs: 0,
        },
      },
      Gate: {
        WaitingSince: (now - 90 * 60 * 1000) * 1e6,
        Decision: '',
        DecidedBy: '',
        DecidedAt: 0,
      },
    })
  );
  c.insert(
    deployment('eu-west', 'd-bl-0000-0000-0000-000000000007', 'successful', {
      JobID: 'billing',
      JobVersion: 7,
      StatusDescription: 'Deployment completed successfully',
      CreateIndex: 180,
      Gate: {
        WaitingSince: (now - 26 * 3600 * 1000) * 1e6,
        Decision: 'approved',
        DecidedBy: SEED_APPROVER,
        DecidedAt: (now - 25 * 3600 * 1000) * 1e6,
      },
    })
  );
}
