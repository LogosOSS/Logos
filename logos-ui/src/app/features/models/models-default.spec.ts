import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideHttpClient } from '@angular/common/http';
import { provideRouter } from '@angular/router';

import { Models } from './models';
import { ModelManagementService } from '../../core/services/model-management.service';
import { ModelRequestService } from '../../core/services/model-request.service';
import { AuthService } from '../../core/auth/services/auth.service';
import { Model } from '../../shared/models/model.model';

/** The model editor moves the one recommended default model between models. */

const SMALL: Model = {
  id: 1, name: 'example-small', description: null, tags: null, aliases: null,
  weight_latency: null, weight_accuracy: null, weight_cost: null, weight_quality: null,
  recommended_default: true,
};
const LARGE: Model = { ...SMALL, id: 2, name: 'example-large', recommended_default: false };

async function boot() {
  const service = {
    getModels: vi.fn().mockResolvedValue([SMALL, LARGE]),
    getModelCapabilities: vi.fn().mockResolvedValue({}),
    getModelAliases: vi.fn().mockResolvedValue([]),
    updateModel: vi.fn().mockResolvedValue(undefined),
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
      { provide: AuthService, useValue: { role: signal('logos_admin'), currentUser: signal(null) } },
      provideRouter([]),
    ],
  }).compileComponents();
  const fx = TestBed.createComponent(Models);
  fx.detectChanges();
  await vi.waitFor(() => expect(fx.componentInstance.loading()).toBe(false));
  return { fx, page: fx.componentInstance, service };
}

describe('Models recommended default', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('moves the default to the edited model and names the model it leaves', async () => {
    const { fx, page, service } = await boot();
    expect(page.currentDefault()?.id).toBe(SMALL.id);

    page.openEditDialog(LARGE);
    expect(page.editRecommendedDefault()).toBe(false);
    page.editRecommendedDefault.set(true);
    expect(page.editDefaultMovesFrom()?.name).toBe('example-small');
    await page.submitEdit();

    expect(service.updateModel).toHaveBeenCalledWith(
      expect.objectContaining({ model_id: LARGE.id, recommended_default: true }),
    );
    const flags = page.models().map((m) => [m.id, m.recommended_default]);
    expect(flags).toEqual([[SMALL.id, false], [LARGE.id, true]]);
    fx.detectChanges();
    const badges = (fx.nativeElement as HTMLElement).querySelectorAll('.default-badge');
    expect(badges).toHaveLength(1);
  });

  it('leaves the default alone when the edit does not touch it', async () => {
    const { page, service } = await boot();
    page.openEditDialog(SMALL);
    expect(page.editRecommendedDefault()).toBe(true);
    expect(page.editDefaultMovesFrom()).toBeNull();
    page.editDesc.set('changed');
    await page.submitEdit();
    expect(service.updateModel.mock.calls[0][0]).not.toHaveProperty('recommended_default');
    expect(page.models().find((m) => m.id === SMALL.id)?.recommended_default).toBe(true);
  });

  it('clears the default on the model that carries it', async () => {
    const { page, service } = await boot();
    page.openEditDialog(SMALL);
    page.editRecommendedDefault.set(false);
    await page.submitEdit();
    expect(service.updateModel).toHaveBeenCalledWith(
      expect.objectContaining({ model_id: SMALL.id, recommended_default: false }),
    );
    expect(page.currentDefault()).toBeNull();
  });
});
