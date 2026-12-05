import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { HttpErrorResponse, provideHttpClient } from '@angular/common/http';
import { provideRouter } from '@angular/router';

import { Models } from './models';
import { ModelManagementService } from '../../core/services/model-management.service';
import { ModelRequestService } from '../../core/services/model-request.service';
import { AuthService } from '../../core/auth/services/auth.service';
import { Model, ModelAliasEntry } from '../../shared/models/model.model';

/**
 * The model editor offers to move an alias that another model carries and
 * asks before it removes an alias that teams or keys are granted.
 */

const SMALL: Model = {
  id: 1, name: 'example-small', description: null, tags: null, aliases: 'small-best, old-best',
  weight_latency: null, weight_accuracy: null, weight_cost: null, weight_quality: null,
};
const LARGE: Model = { ...SMALL, id: 2, name: 'example-large', aliases: 'local-best' };

const ALIASES: ModelAliasEntry[] = [
  { id: 10, alias: 'local-best', model_id: 2, model_name: 'example-large', team_grants: 2, key_grants: 1 },
  { id: 11, alias: 'small-best', model_id: 1, model_name: 'example-small', team_grants: 0, key_grants: 0 },
  { id: 12, alias: 'old-best', model_id: 1, model_name: 'example-small', team_grants: 1, key_grants: 0 },
];

async function boot() {
  const service = {
    getModels: vi.fn().mockResolvedValue([SMALL, LARGE]),
    getModelCapabilities: vi.fn().mockResolvedValue({}),
    getModelAliases: vi.fn().mockResolvedValue(ALIASES),
    updateModel: vi.fn().mockResolvedValue(undefined),
    addModel: vi.fn().mockResolvedValue(3),
  };
  await TestBed.configureTestingModule({
    imports: [Models],
    providers: [
      provideHttpClient(),
      { provide: ModelManagementService, useValue: service },
      {
        provide: ModelRequestService,
        useValue: {
          list: vi.fn().mockResolvedValue({ models: [], require_admin_license_approval: true }),
          recheckGated: vi.fn().mockResolvedValue(undefined),
        },
      },
      { provide: AuthService, useValue: { role: signal('app_developer'), currentUser: signal(null) } },
      provideRouter([]),
    ],
  }).compileComponents();
  const fx = TestBed.createComponent(Models);
  fx.detectChanges();
  await vi.waitFor(() => expect(fx.componentInstance.loading()).toBe(false));
  return { fx, page: fx.componentInstance, service };
}

describe('Models alias editor', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('offers to move an alias of another model and moves it with the edit', async () => {
    const { page, service } = await boot();
    page.openEditDialog(SMALL);
    await vi.waitFor(() => expect(page.aliasIndex().size).toBe(3));

    page.editAliases.set('small-best, old-best, Local-Best');
    expect(page.editForeignAliases().map((a) => a.alias)).toEqual(['local-best']);
    expect(page.editBlockingAliases()).toHaveLength(1);
    await page.submitEdit();
    expect(service.updateModel).not.toHaveBeenCalled();

    page.toggleAliasMove('edit', 'local-best');
    expect(page.isAliasMoveStaged('edit', 'LOCAL-BEST')).toBe(true);
    expect(page.editBlockingAliases()).toHaveLength(0);
    await page.submitEdit();

    expect(service.updateModel).toHaveBeenCalledTimes(1);
    expect(service.updateModel).toHaveBeenCalledWith(
      expect.objectContaining({
        model_id: 1,
        aliases: ['small-best', 'old-best', 'Local-Best'],
        move_aliases: ['local-best'],
      }),
    );
    expect(page.editTarget()).toBeNull();
  });

  it('asks before removing an alias that carries grants and names the grants', async () => {
    const { page, service } = await boot();
    page.openEditDialog(SMALL);
    await vi.waitFor(() => expect(page.aliasIndex().size).toBe(3));

    page.editAliases.set('small-best');
    await page.submitEdit();

    expect(service.updateModel).not.toHaveBeenCalled();
    expect(page.removeAliasesConfirm()).toBe(true);
    expect(page.removedAliasesMessage()).toContain('old-best (1 team grant)');

    await page.submitEdit(true);
    expect(service.updateModel).toHaveBeenCalledWith(expect.objectContaining({ aliases: ['small-best'] }));
    expect(page.removeAliasesConfirm()).toBe(false);
  });

  it('removes an alias without grants without asking', async () => {
    const { page, service } = await boot();
    page.openEditDialog(SMALL);
    await vi.waitFor(() => expect(page.aliasIndex().size).toBe(3));

    page.editAliases.set('old-best');
    await page.submitEdit();

    expect(page.removeAliasesConfirm()).toBe(false);
    expect(service.updateModel).toHaveBeenCalledWith(expect.objectContaining({ aliases: ['old-best'] }));
  });

  it('creates a new model first and then moves the marked alias to it', async () => {
    const { page, service } = await boot();
    page.openAddDialog();
    await vi.waitFor(() => expect(page.aliasIndex().size).toBe(3));
    page.addName.set('example-next');
    page.addAliases.set('next-best, local-best');

    expect(page.addForeignAliases().map((a) => a.alias)).toEqual(['local-best']);
    expect(page.grantSummary(page.addForeignAliases()[0])).toBe('2 team grants and 1 key grant');
    page.toggleAliasMove('add', 'local-best');
    await page.submitAdd();

    expect(service.addModel).toHaveBeenCalledWith(expect.objectContaining({ aliases: ['next-best'] }));
    expect(service.updateModel).toHaveBeenCalledWith(
      expect.objectContaining({ model_id: 3, move_aliases: ['local-best'] }),
    );
    expect(page.addOpen()).toBe(false);
  });

  it('shows the collision message of the server when a save is rejected', async () => {
    const { page, service } = await boot();
    service.getModelAliases.mockRejectedValue(new Error('offline'));
    service.updateModel.mockRejectedValue(new HttpErrorResponse({
      status: 400, error: { error: "Alias 'local-best' is already assigned to another model" },
    }));
    page.openEditDialog(SMALL);
    page.editAliases.set('small-best, old-best, local-best');
    await page.submitEdit();

    expect(page.editError()).toBe("Alias 'local-best' is already assigned to another model");
  });

  it('keeps the staged move when the edit is rejected, because nothing was saved', async () => {
    const { page, service } = await boot();
    service.updateModel.mockRejectedValueOnce(new HttpErrorResponse({
      status: 400, error: { error: "A model named 'example-large' already exists" },
    }));
    page.openEditDialog(SMALL);
    await vi.waitFor(() => expect(page.aliasIndex().size).toBe(3));
    page.editName.set('example-large');
    page.editAliases.set('small-best, old-best, local-best');
    page.toggleAliasMove('edit', 'local-best');
    await page.submitEdit();

    expect(page.editError()).toBe("A model named 'example-large' already exists");
    expect(page.isAliasMoveStaged('edit', 'local-best')).toBe(true);
    expect(page.editTarget()).not.toBeNull();
  });

  it('waits for the grant counts before it removes an alias', async () => {
    const { page, service } = await boot();
    service.getModelAliases.mockRejectedValueOnce(new Error('offline'));
    page.openEditDialog(SMALL);
    await vi.waitFor(() => expect(page.aliasIndexState()).toBe('error'));

    page.editAliases.set('small-best');
    expect(page.editAliasGrantsUnknown()).toBe(true);
    await page.submitEdit();
    await page.submitEdit(true);
    expect(service.updateModel).not.toHaveBeenCalled();

    page.retryAliasIndex();
    await vi.waitFor(() => expect(page.aliasIndexState()).toBe('loaded'));
    expect(page.editAliasGrantsUnknown()).toBe(false);
    await page.submitEdit();
    expect(page.removeAliasesConfirm()).toBe(true);
    expect(service.updateModel).not.toHaveBeenCalled();
  });

  it('saves an edit that keeps every alias while the grant counts are unknown', async () => {
    const { page, service } = await boot();
    service.getModelAliases.mockRejectedValueOnce(new Error('offline'));
    page.openEditDialog(SMALL);
    await vi.waitFor(() => expect(page.aliasIndexState()).toBe('error'));

    page.editDesc.set('Updated description');
    expect(page.editAliasGrantsUnknown()).toBe(false);
    await page.submitEdit();
    expect(service.updateModel).toHaveBeenCalledWith(expect.objectContaining({ description: 'Updated description' }));
  });
});
